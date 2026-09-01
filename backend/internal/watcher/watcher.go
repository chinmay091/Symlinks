package watcher

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"symlinks/internal/models"
)

// Watcher monitors directories for filesystem events and dispatches
// matching file events to a processing channel.
type Watcher struct {
	fsw       *fsnotify.Watcher
	debouncer *Debouncer
	rules     []models.Rule
	events    chan models.FileEvent
	logger    *log.Logger
}

// New creates a Watcher that monitors source directories defined in rules.
// Events for matching files are sent to the returned channel.
func New(rules []models.Rule, cooldown time.Duration, bufferSize int, logger *log.Logger) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	if logger == nil {
		logger = log.Default()
	}

	return &Watcher{
		fsw:       fsw,
		debouncer: NewDebouncer(cooldown),
		rules:     rules,
		events:    make(chan models.FileEvent, bufferSize),
		logger:    logger,
	}, nil
}

// Events returns the read-only channel of matched file events.
func (w *Watcher) Events() <-chan models.FileEvent {
	return w.events
}

// UpdateRules replaces the active rule set and updates watched directories.
// Called by the hot-reloader when rules.json changes.
func (w *Watcher) UpdateRules(newRules []models.Rule) {
	// Remove watches for old rules
	for _, rule := range w.rules {
		w.fsw.Remove(rule.Source)
	}

	w.rules = newRules

	// Add watches for new rules
	for _, rule := range newRules {
		w.addWatch(rule)
	}
}

// Start begins watching for filesystem events. It blocks until ctx
// is cancelled. On cancellation, it drains any pending debounced
// events and closes the events channel.
func (w *Watcher) Start(ctx context.Context) {
	// Register source directories with fsnotify
	for _, rule := range w.rules {
		w.addWatch(rule)
	}

	defer func() {
		w.debouncer.CancelAll()
		close(w.events)
		w.fsw.Close()
		w.logger.Println("watcher stopped")
	}()

	for {
		select {
		case event, ok := <-w.fsw.Events:
			if !ok {
				return
			}
			if event.Has(fsnotify.Create) || event.Has(fsnotify.Write) || event.Has(fsnotify.Rename) {
				// If a new directory was created inside a recursive watch,
				// add it to the watcher
				if event.Has(fsnotify.Create) {
					if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
						w.fsw.Add(event.Name)
						w.logger.Printf("watching new subdirectory: '%s'", event.Name)
						continue
					}
				}
				w.handleEvent(event)
			}
		case err, ok := <-w.fsw.Errors:
			if !ok {
				return
			}
			w.logger.Printf("ERROR: fsnotify: %v", err)
		case <-ctx.Done():
			return
		}
	}
}

// addWatch adds a directory (and its subdirectories if recursive) to fsnotify.
func (w *Watcher) addWatch(rule models.Rule) {
	if err := w.fsw.Add(rule.Source); err != nil {
		w.logger.Printf("ERROR: failed to watch '%s': %v", rule.Source, err)
	} else {
		w.logger.Printf("watching directory: '%s'", rule.Source)
	}

	// If recursive, walk subdirectories and add them too
	if rule.Recursive {
		filepath.WalkDir(rule.Source, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && path != rule.Source {
				if err := w.fsw.Add(path); err != nil {
					w.logger.Printf("ERROR: failed to watch subdir '%s': %v", path, err)
				} else {
					w.logger.Printf("watching subdirectory: '%s'", path)
				}
			}
			return nil
		})
	}
}

// handleEvent checks if the event matches a rule and debounces it.
func (w *Watcher) handleEvent(event fsnotify.Event) {
	rule, matched := w.matchRule(event.Name)
	if !matched {
		return
	}

	fileName := filepath.Base(event.Name)
	destPath := filepath.Join(rule.Destination, fileName)

	w.debouncer.Debounce(event.Name, func() {
		w.logger.Printf("event: '%s' matched rule (-> '%s')", event.Name, rule.Destination)
		w.events <- models.FileEvent{
			SourcePath: event.Name,
			DestPath:   destPath,
			FileName:   fileName,
			Rule:       rule,
			Timestamp:  time.Now(),
		}
	})
}

// matchRule finds the first rule whose source directory contains the
// given path and whose extension filter (if any) matches.
func (w *Watcher) matchRule(path string) (models.Rule, bool) {
	cleanPath := filepath.Clean(path)

	for _, rule := range w.rules {
		cleanSource := filepath.Clean(rule.Source)
		if !strings.HasPrefix(cleanPath, cleanSource) {
			continue
		}

		// Extension check using backward-compatible method
		exts := rule.EffectiveExtensions()
		if len(exts) > 0 {
			ext := strings.ToLower(filepath.Ext(path))
			allowed := false
			for _, aext := range exts {
				if ext == strings.ToLower(aext) {
					allowed = true
					break
				}
			}
			if !allowed {
				continue
			}
		}
		return rule, true
	}
	return models.Rule{}, false
}
