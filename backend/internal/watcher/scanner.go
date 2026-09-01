package watcher

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FileEntry represents a file discovered during a directory scan.
type FileEntry struct {
	Path    string
	Size    int64
	ModTime time.Time
}

// Scanner performs concurrent recursive directory scans and detects
// files that appeared between scans (catching events fsnotify may drop).
type Scanner struct {
	dirs     []string
	interval time.Duration
	logger   *log.Logger

	mu       sync.Mutex
	snapshot map[string]FileEntry // path → entry from last scan
}

// NewScanner creates a Scanner for the given directories with the
// specified scan interval.
func NewScanner(dirs []string, interval time.Duration, logger *log.Logger) *Scanner {
	return &Scanner{
		dirs:     dirs,
		interval: interval,
		logger:   logger,
		snapshot: make(map[string]FileEntry),
	}
}

// Run performs periodic scans until ctx is cancelled. On each scan,
// it compares the current filesystem state against the previous snapshot.
// New files (not seen in the previous snapshot) are sent to the found channel.
func (s *Scanner) Run(ctx context.Context, found chan<- FileEntry) {
	// Initial scan to build baseline snapshot
	s.logger.Println("scanner: building initial snapshot...")
	current := s.scanAll(ctx)
	s.mu.Lock()
	s.snapshot = current
	s.mu.Unlock()
	s.logger.Printf("scanner: initial snapshot has %d files", len(current))

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.scan(ctx, found)
		case <-ctx.Done():
			s.logger.Println("scanner: stopped")
			return
		}
	}
}

// scan performs one scan cycle, comparing against the previous snapshot.
func (s *Scanner) scan(ctx context.Context, found chan<- FileEntry) {
	current := s.scanAll(ctx)

	s.mu.Lock()
	prev := s.snapshot
	s.snapshot = current
	s.mu.Unlock()

	// Find new files: in current but not in previous
	newCount := 0
	for path, entry := range current {
		if _, existed := prev[path]; !existed {
			newCount++
			select {
			case found <- entry:
			case <-ctx.Done():
				return
			}
		}
	}

	if newCount > 0 {
		s.logger.Printf("scanner: found %d new file(s) missed by fsnotify", newCount)
	}
}

// scanAll concurrently walks all directories and returns a map of all files.
func (s *Scanner) scanAll(ctx context.Context) map[string]FileEntry {
	result := make(map[string]FileEntry)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, dir := range s.dirs {
		wg.Add(1)
		go func(d string) {
			defer wg.Done()
			entries := s.walkDir(ctx, d)
			mu.Lock()
			for path, entry := range entries {
				result[path] = entry
			}
			mu.Unlock()
		}(dir)
	}

	wg.Wait()
	return result
}

// walkDir recursively walks a directory and returns all file entries.
func (s *Scanner) walkDir(ctx context.Context, root string) map[string]FileEntry {
	entries := make(map[string]FileEntry)

	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		// Check for cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if err != nil {
			s.logger.Printf("scanner: error walking '%s': %v", path, err)
			return nil // continue walking
		}

		if d.IsDir() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil
		}

		entries[path] = FileEntry{
			Path:    path,
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}
		return nil
	})

	return entries
}
