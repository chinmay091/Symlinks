package watcher

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"symlinks/internal/models"
	"symlinks/internal/rules"
)

// Watcher decides which files are ready to be processed and dispatches them
// to a processing channel. It hears about files from filesystem events and
// from Submit; both wait out the same cooldown.
type Watcher struct {
	fsw       *fsnotify.Watcher
	debouncer *Debouncer
	events    chan models.FileEvent
	done      chan struct{} // closed on shutdown, releases blocked sends
	logger    *log.Logger

	rules atomic.Pointer[[]models.Rule]

	// watchMu guards watched and calls to fsw.Add. Those wait for fsnotify,
	// which in turn waits for Start's loop to take its events, so the loop
	// must never wait for watchMu itself.
	watchMu sync.Mutex
	watched map[string]bool // by lower-case path

	// Ignore lists files that must never be touched, whatever the rules say.
	// Must be set before Start.
	Ignore []string

	// OnMissed is called when files may have arrived unnoticed: watches were
	// only just set up, or Windows dropped notifications. Must be set before
	// Start.
	OnMissed func()
}

// New creates a Watcher that monitors source directories defined in rules.
// Events for matching files are sent to the returned channel.
func New(ruleList []models.Rule, cooldown time.Duration, bufferSize int, logger *log.Logger) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	if logger == nil {
		logger = log.Default()
	}

	w := &Watcher{
		fsw:       fsw,
		debouncer: NewDebouncer(cooldown),
		watched:   make(map[string]bool),
		events:    make(chan models.FileEvent, bufferSize),
		done:      make(chan struct{}),
		logger:    logger,
		OnMissed:  func() {},
	}
	w.rules.Store(&ruleList)
	return w, nil
}

// Events returns the read-only channel of matched file events.
func (w *Watcher) Events() <-chan models.FileEvent {
	return w.events
}

// UpdateRules replaces the active rule set and updates watched directories.
// Called by the hot-reloader when rules.json changes. Folders that are already
// watched are left alone, so none of their events are lost.
func (w *Watcher) UpdateRules(newRules []models.Rule) {
	w.rules.Store(&newRules)
	w.updateWatches()
}

// updateWatches watches every folder the rules need. Folders that no rule
// needs any more stay watched until the daemon restarts, and their events are
// ignored: when events are pending, fsnotify's Remove can close a handle
// twice on Windows, which may by then belong to a file being copied.
func (w *Watcher) updateWatches() {
	w.watchMu.Lock()
	defer w.watchMu.Unlock()

	for _, folder := range sourceFolders(*w.rules.Load()) {
		w.watch(folder.path)

		// If recursive, walk subdirectories and add them too
		if folder.recursive {
			filepath.WalkDir(folder.path, func(path string, d os.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					w.watch(path)
				}
				return nil
			})
		}
	}

	w.OnMissed()
}

// watch adds one directory to fsnotify unless it is there already. Needs
// watchMu.
func (w *Watcher) watch(path string) {
	key := strings.ToLower(path)
	if w.watched[key] {
		return
	}
	if err := w.fsw.Add(path); err != nil {
		w.logger.Printf("ERROR: failed to watch '%s': %v", path, err)
		return
	}
	w.watched[key] = true
	w.logger.Printf("watching directory: '%s'", path)
}

// Start begins watching for filesystem events. It blocks until ctx is
// cancelled, then closes the events channel. Files still waiting out their
// cooldown are left for the scan at the next start.
func (w *Watcher) Start(ctx context.Context) {
	go w.updateWatches()

	defer func() {
		close(w.done)
		w.debouncer.CancelAll()
		close(w.events) // nothing can send any more
		w.fsw.Close()
		w.logger.Println("watcher stopped")
	}()

	for {
		select {
		case event, ok := <-w.fsw.Events:
			if !ok {
				return
			}
			if event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
				go w.forget(event.Name)
			}
			if event.Has(fsnotify.Create) {
				if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
					go w.addSubdirectory(event.Name)
					continue
				}
			}
			if event.Has(fsnotify.Create) || event.Has(fsnotify.Write) {
				w.handle(event.Name)
			}
		case err, ok := <-w.fsw.Errors:
			if !ok {
				return
			}
			w.logger.Printf("ERROR: fsnotify: %v", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				w.OnMissed()
			}
		case <-ctx.Done():
			return
		}
	}
}

// forget notes that a path is gone. If it was a watched directory, fsnotify
// has dropped it already.
func (w *Watcher) forget(path string) {
	w.watchMu.Lock()
	defer w.watchMu.Unlock()
	delete(w.watched, strings.ToLower(path))
}

// addSubdirectory watches a directory created inside a recursive rule's
// source, along with anything that was put in it before the watch began.
func (w *Watcher) addSubdirectory(dir string) {
	if !rules.InRecursiveSource(dir, *w.rules.Load()) {
		return
	}
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			w.watchMu.Lock()
			w.watch(path) // before WalkDir lists it, so nothing slips between
			w.watchMu.Unlock()
		} else {
			w.handle(path)
		}
		return nil
	})
}

// Submit offers a file found by other means than a filesystem event. Files
// that are already waiting out their cooldown are left to it.
func (w *Watcher) Submit(path string) {
	if !w.debouncer.Pending(path) {
		w.handle(path)
	}
}

// handle debounces a file if a rule covers it.
func (w *Watcher) handle(path string) {
	for _, ignored := range w.Ignore {
		if strings.EqualFold(path, ignored) {
			return
		}
	}
	if rules.Covered(path, *w.rules.Load()) {
		w.debouncer.Debounce(path, func() { w.dispatch(path) })
	}
}

// dispatch sends a file that has settled down the pipeline. The rule is
// picked here, so that it's the one that applies now to the finished file.
func (w *Watcher) dispatch(path string) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return // gone already
	}
	rule, reason, ok := rules.Match(path, info, *w.rules.Load())
	if !ok {
		if reason != "" {
			w.logger.Printf("event: skip '%s': %s", path, reason)
		}
		return
	}

	w.logger.Printf("event: '%s' matched rule (-> '%s')", path, rule.Destination)
	fileName := filepath.Base(path)
	event := models.FileEvent{
		SourcePath: path,
		DestPath:   filepath.Join(rule.Destination, fileName),
		FileName:   fileName,
		Rule:       rule,
		Timestamp:  time.Now(),
	}
	select {
	case w.events <- event:
	case <-w.done:
	}
}
