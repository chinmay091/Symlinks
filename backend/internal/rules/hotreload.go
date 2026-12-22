package rules

import (
	"context"
	"log"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"symlinks/internal/models"
)

// HotReloader watches rules.json for changes and atomically swaps
// the active rule set. Readers access the current rules via Load()
// which is a single atomic pointer read — zero contention.
type HotReloader struct {
	path    string
	current atomic.Pointer[[]models.Rule]
	logger  *log.Logger

	// OnReload is called after rules are successfully reloaded.
	// It receives the new rules and the old rules for diffing.
	OnReload func(newRules, oldRules []models.Rule)
}

// NewHotReloader creates a HotReloader that watches the given rules file.
// It loads the initial rules immediately.
func NewHotReloader(path string, logger *log.Logger) (*HotReloader, error) {
	initial, err := Load(path)
	if err != nil {
		return nil, err
	}

	hr := &HotReloader{
		path:   path,
		logger: logger,
	}
	hr.current.Store(&initial)

	return hr, nil
}

// Rules returns the current rule set via an atomic pointer load.
// This is the read path — called on every filesystem event.
// Zero contention, no lock.
func (hr *HotReloader) Rules() []models.Rule {
	return *hr.current.Load()
}

// Watch monitors the rules file for changes and reloads on modification.
// It blocks until ctx is cancelled.
func (hr *HotReloader) Watch(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		hr.logger.Printf("hot-reload: failed to create watcher: %v", err)
		return
	}
	defer watcher.Close()

	// Watch the folder, not the file: many editors save by replacing the
	// file, which would end a watch on the file itself.
	if err := watcher.Add(filepath.Dir(hr.path)); err != nil {
		hr.logger.Printf("hot-reload: failed to watch '%s': %v", hr.path, err)
		return
	}

	hr.logger.Printf("hot-reload: watching '%s' for changes", hr.path)

	// Debounce rapid writes (editors may write multiple times on save)
	var debounceTimer *time.Timer

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if !strings.EqualFold(filepath.Base(event.Name), filepath.Base(hr.path)) {
				continue
			}
			if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) {
				if debounceTimer != nil {
					debounceTimer.Stop()
				}
				debounceTimer = time.AfterFunc(500*time.Millisecond, func() {
					hr.reload()
				})
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			hr.logger.Printf("hot-reload: watcher error: %v", err)

		case <-ctx.Done():
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			hr.logger.Println("hot-reload: stopped")
			return
		}
	}
}

// reload reads the rules file and atomically swaps the active rule set.
func (hr *HotReloader) reload() {
	newRules, err := Load(hr.path)
	if err != nil {
		hr.logger.Printf("hot-reload: failed to parse rules: %v (keeping old rules)", err)
		return
	}

	oldRules := hr.Rules()
	hr.current.Store(&newRules)
	hr.logger.Printf("hot-reload: reloaded %d rule(s)", len(newRules))

	if hr.OnReload != nil {
		hr.OnReload(newRules, oldRules)
	}
}
