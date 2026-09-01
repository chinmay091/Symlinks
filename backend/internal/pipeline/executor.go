package pipeline

import (
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"symlinks/internal/models"
	"symlinks/internal/mover"
)

// Executor is the third pipeline stage. It performs the actual file
// operations: move, copy, compress, and handles conflict resolution.
// In dry-run mode, it logs what would happen without touching files.
type Executor struct {
	in     <-chan models.FileEvent
	out    chan models.Result
	logger *log.Logger
}

// NewExecutor creates an Executor reading from in.
func NewExecutor(in <-chan models.FileEvent, bufSize int, logger *log.Logger) *Executor {
	return &Executor{
		in:     in,
		out:    make(chan models.Result, bufSize),
		logger: logger,
	}
}

// Out returns the output channel of results for the notify stage.
func (e *Executor) Out() <-chan models.Result {
	return e.out
}

// Run processes events until the input channel is closed.
func (e *Executor) Run() {
	defer close(e.out)

	for event := range e.in {
		result := e.execute(event)
		e.out <- result
	}
}

// execute performs the file operation chain for a single event.
func (e *Executor) execute(event models.FileEvent) models.Result {
	start := time.Now()

	// Verify source still exists
	if _, err := os.Stat(event.SourcePath); os.IsNotExist(err) {
		return models.Result{
			Event:  event,
			Method: "skip",
			Error:  fmt.Errorf("source no longer exists"),
		}
	}

	actions := event.Rule.EffectiveActions()

	var lastResult models.Result
	executed := false

	for _, action := range actions {
		switch action.Type {
		case models.ActionRename:
			// Rename is handled by the transformer (path update only).
			// The actual file move happens via move/copy action.
			continue

		case models.ActionMove:
			lastResult = e.executeMove(event, start)
			executed = true

		case models.ActionCopy:
			lastResult = e.executeCopy(event, start)
			executed = true

		case models.ActionCompress:
			lastResult = e.executeCompress(event, action, start)
			executed = true
		}

		// If an action failed, stop the chain
		if lastResult.Error != nil {
			return lastResult
		}
	}

	if !executed {
		// No actionable actions found — default to move
		return e.executeMove(event, start)
	}

	return lastResult
}

// executeMove moves the file, handling conflicts and dry-run.
func (e *Executor) executeMove(event models.FileEvent, start time.Time) models.Result {
	destPath, conflict, err := e.resolveConflict(event)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	if conflict == "skipped" {
		e.logger.Printf("SKIP: '%s' — destination exists, conflict=skip", event.FileName)
		return models.Result{
			Event: event, Success: true, Method: "skip",
			Conflict: conflict, Duration: time.Since(start),
		}
	}

	if event.DryRun {
		e.logger.Printf("DRY-RUN: would move '%s' -> '%s'", event.SourcePath, destPath)
		return models.Result{
			Event: event, Success: true, Method: "dry_run",
			Action: models.ActionMove, Conflict: conflict, Duration: time.Since(start),
		}
	}

	result, err := mover.Move(event.SourcePath, destPath)
	if err != nil {
		e.logger.Printf("ERROR: move '%s': %v", event.FileName, err)
		return models.Result{
			Event: event, Error: err, Action: models.ActionMove,
			Duration: time.Since(start),
		}
	}

	e.logger.Printf("MOVED: '%s' -> '%s' [%s, %s]",
		event.FileName, destPath, result.Method, result.Duration.Round(time.Millisecond))

	return models.Result{
		Event: event, Success: true, Method: result.Method,
		SourceHash: result.SourceHash, DestHash: result.DestHash,
		BytesMoved: result.BytesCopied, Action: models.ActionMove,
		Conflict: conflict, Duration: time.Since(start),
	}
}

// executeCopy copies the file without deleting the source.
func (e *Executor) executeCopy(event models.FileEvent, start time.Time) models.Result {
	destPath, conflict, err := e.resolveConflict(event)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	if conflict == "skipped" {
		return models.Result{
			Event: event, Success: true, Method: "skip",
			Conflict: conflict, Duration: time.Since(start),
		}
	}

	if event.DryRun {
		e.logger.Printf("DRY-RUN: would copy '%s' -> '%s'", event.SourcePath, destPath)
		return models.Result{
			Event: event, Success: true, Method: "dry_run",
			Action: models.ActionCopy, Duration: time.Since(start),
		}
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}

	src, err := os.Open(event.SourcePath)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	defer src.Close()

	dst, err := os.Create(destPath)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	defer dst.Close()

	n, err := io.Copy(dst, src)
	if err != nil {
		os.Remove(destPath)
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}

	e.logger.Printf("COPIED: '%s' -> '%s' [%d bytes]", event.FileName, destPath, n)
	return models.Result{
		Event: event, Success: true, Method: "copy",
		BytesMoved: n, Action: models.ActionCopy,
		Conflict: conflict, Duration: time.Since(start),
	}
}

// executeCompress compresses the file using gzip.
func (e *Executor) executeCompress(event models.FileEvent, action models.ActionConfig, start time.Time) models.Result {
	gzPath := event.SourcePath + ".gz"
	dest := action.Destination
	if dest != "" {
		gzPath = filepath.Join(dest, event.FileName+".gz")
	}

	if event.DryRun {
		e.logger.Printf("DRY-RUN: would compress '%s' -> '%s'", event.SourcePath, gzPath)
		return models.Result{
			Event: event, Success: true, Method: "dry_run",
			Action: models.ActionCompress, Duration: time.Since(start),
		}
	}

	if err := os.MkdirAll(filepath.Dir(gzPath), 0o755); err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}

	src, err := os.Open(event.SourcePath)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	defer src.Close()

	dst, err := os.Create(gzPath)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	defer dst.Close()

	gz := gzip.NewWriter(dst)
	n, err := io.Copy(gz, src)
	if err != nil {
		gz.Close()
		os.Remove(gzPath)
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	if err := gz.Close(); err != nil {
		os.Remove(gzPath)
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}

	// Delete original after successful compression
	src.Close()
	os.Remove(event.SourcePath)

	e.logger.Printf("COMPRESSED: '%s' -> '%s' [%d bytes]", event.FileName, gzPath, n)
	return models.Result{
		Event: event, Success: true, Method: "compress_gzip",
		BytesMoved: n, Action: models.ActionCompress,
		Duration: time.Since(start),
	}
}

// resolveConflict checks if the destination exists and applies the conflict policy.
// Returns the (possibly modified) destination path, conflict description, and error.
func (e *Executor) resolveConflict(event models.FileEvent) (string, string, error) {
	destPath := event.DestPath
	policy := event.Rule.EffectiveConflictPolicy()

	info, err := os.Stat(destPath)
	if os.IsNotExist(err) {
		return destPath, "", nil // no conflict
	}
	if err != nil {
		return "", "", fmt.Errorf("checking destination: %w", err)
	}

	switch policy {
	case models.ConflictSkip:
		return destPath, "skipped", nil

	case models.ConflictOverwrite:
		return destPath, "overwritten", nil

	case models.ConflictRename:
		newPath := findAvailableName(destPath)
		return newPath, fmt.Sprintf("renamed to %s", filepath.Base(newPath)), nil

	case models.ConflictKeepNewest:
		srcInfo, err := os.Stat(event.SourcePath)
		if err != nil {
			return "", "", fmt.Errorf("stat source for age comparison: %w", err)
		}
		if info.ModTime().After(srcInfo.ModTime()) {
			// Destination is newer — skip
			return destPath, "skipped (dest newer)", nil
		}
		return destPath, "overwritten (source newer)", nil

	default:
		return destPath, "overwritten", nil
	}
}

// findAvailableName generates a unique filename by appending _1, _2, etc.
func findAvailableName(path string) string {
	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)

	for i := 1; i < 10000; i++ {
		candidate := fmt.Sprintf("%s_%d%s", base, i, ext)
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
	}
	// Fallback: timestamp-based
	return fmt.Sprintf("%s_%d%s", base, time.Now().UnixNano(), ext)
}
