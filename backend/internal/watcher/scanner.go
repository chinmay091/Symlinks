package watcher

import (
	"context"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"symlinks/internal/models"
)

// Scanner periodically lists every file in the rules' source folders. It
// catches whatever change notifications can't: files that were there before
// the daemon started or the rule was added, notifications Windows dropped,
// files that were in use, and files that had to reach a certain age.
type Scanner struct {
	rules    func() []models.Rule
	found    func(path string, info fs.FileInfo)
	interval time.Duration
	trigger  chan struct{}
	logger   *log.Logger
}

// NewScanner creates a Scanner. found is called for every file on every
// scan, possibly from several goroutines at once.
func NewScanner(rules func() []models.Rule, found func(path string, info fs.FileInfo), interval time.Duration, logger *log.Logger) *Scanner {
	return &Scanner{
		rules:    rules,
		found:    found,
		interval: interval,
		trigger:  make(chan struct{}, 1),
		logger:   logger,
	}
}

// Trigger requests a scan now instead of at the next interval.
func (s *Scanner) Trigger() {
	select {
	case s.trigger <- struct{}{}:
	default: // one is already waiting
	}
}

// Run scans immediately and then at every interval or Trigger until ctx is
// cancelled.
func (s *Scanner) Run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		s.scanAll(ctx)

		select {
		case <-ticker.C:
		case <-s.trigger:
		case <-ctx.Done():
			s.logger.Println("scanner: stopped")
			return
		}
	}
}

// scanAll concurrently lists all source folders. A folder is walked with its
// subfolders if any of its rules is recursive.
func (s *Scanner) scanAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, folder := range sourceFolders(s.rules()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.walkDir(ctx, folder.path, folder.recursive)
		}()
	}
	wg.Wait()
}

type sourceFolder struct {
	path      string
	recursive bool // at least one rule on it is
}

// sourceFolders returns each distinct source folder once. The watcher and
// the scanner both use it, so that they agree on how a file's path is spelled.
func sourceFolders(ruleList []models.Rule) map[string]sourceFolder {
	folders := make(map[string]sourceFolder)
	for _, rule := range ruleList {
		path := filepath.Clean(rule.Source)
		key := strings.ToLower(path)
		folder, found := folders[key]
		if !found {
			folder.path = path
		}
		folder.recursive = folder.recursive || rule.Recursive
		folders[key] = folder
	}
	return folders
}

// walkDir reports every file in root.
func (s *Scanner) walkDir(ctx context.Context, root string, recurse bool) {
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		// Check for cancellation
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err != nil {
			s.logger.Printf("scanner: error walking '%s': %v", path, err)
			return nil // continue walking
		}

		if d.IsDir() {
			if path != root && !recurse {
				return filepath.SkipDir
			}
			return nil
		}

		if info, err := d.Info(); err == nil {
			s.found(path, info)
		}
		return nil
	})
}
