package pipeline

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"symlinks/internal/models"
	"symlinks/internal/mover"
	"symlinks/internal/store"
)

// Executor is the third pipeline stage. It performs the actual file
// operations: move, copy, compress, and handles conflict resolution.
// In dry-run mode, it logs what would happen without touching files.
type Executor struct {
	in     <-chan models.FileEvent
	out    chan models.Result
	ledger *store.Ledger
	logger *log.Logger
}

// NewExecutor creates an Executor reading from in.
func NewExecutor(in <-chan models.FileEvent, bufSize int, ledger *store.Ledger, logger *log.Logger) *Executor {
	return &Executor{
		in:     in,
		out:    make(chan models.Result, bufSize),
		ledger: ledger,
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
		if result, ok := e.execute(event); ok {
			e.out <- result
		}
	}
}

// execute processes a single event. It returns false if there was nothing to
// do (the file is gone or was already handled) or the file is in use, in
// which case the scanner offers it again on its next pass.
func (e *Executor) execute(event models.FileEvent) (models.Result, bool) {
	info, err := os.Stat(event.SourcePath)
	if err != nil {
		e.logger.Printf("GONE: '%s' is no longer there", event.FileName)
		return models.Result{}, false
	}
	if e.ledger.Handled(event.SourcePath, event.Rule, info) {
		return models.Result{}, false
	}

	// Check before the first action, so that a chain doesn't stop half-way
	src, err := mover.OpenSource(event.SourcePath, event.Rule.RemovesSource())
	if err == nil {
		src.Close()
	}
	var result models.Result
	if !errors.Is(err, mover.ErrBusy) {
		result = e.runActions(event)
		err = result.Error
	}
	if errors.Is(err, mover.ErrBusy) {
		e.logger.Printf("WAIT: '%s' is in use, will try again", event.FileName)
		return models.Result{}, false
	}

	copied := result.Success && result.Method == "copy"
	if copied || !result.Success || result.Method == "skip" || result.Method == "dry_run" {
		e.ledger.MarkHandled(event.SourcePath, event.Rule, info, copied)
	}
	return result, true
}

// runActions performs the file operation chain for a single event.
func (e *Executor) runActions(event models.FileEvent) models.Result {
	start := time.Now()
	actions := event.Rule.EffectiveActions()

	var lastResult models.Result
	executed := false

	for _, action := range actions {
		event := event
		if action.Destination != "" {
			event.DestPath = filepath.Join(action.Destination, event.FileName)
		} else if event.Rule.Destination != "" {
			event.DestPath = filepath.Join(event.Rule.Destination, event.FileName)
		}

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
	destPath, conflict, skip, err := e.resolveConflict(event)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	event.DestPath = destPath
	if skip {
		e.logger.Printf("SKIP: '%s' — destination exists, %s", event.FileName, conflict)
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

	result, err := mover.Move(event.SourcePath, destPath, e.ledger)
	if errors.Is(err, mover.ErrBusy) {
		return models.Result{Event: event, Error: err}
	}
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
	destPath, conflict, skip, err := e.resolveConflict(event)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	event.DestPath = destPath
	if skip {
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

	result, err := mover.Copy(event.SourcePath, destPath, e.ledger)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}

	e.logger.Printf("COPIED: '%s' -> '%s' [%d bytes]", event.FileName, destPath, result.BytesCopied)
	return models.Result{
		Event: event, Success: true, Method: result.Method,
		SourceHash: result.SourceHash, DestHash: result.DestHash,
		BytesMoved: result.BytesCopied, Action: models.ActionCopy,
		Conflict: conflict, Duration: time.Since(start),
	}
}

// executeCompress compresses the file using gzip.
func (e *Executor) executeCompress(event models.FileEvent, action models.ActionConfig, start time.Time) models.Result {
	event.DestPath = event.SourcePath + ".gz"
	if action.Destination != "" {
		event.DestPath = filepath.Join(action.Destination, event.FileName+".gz")
	}

	gzPath, conflict, skip, err := e.resolveConflict(event)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}
	event.DestPath = gzPath
	if skip {
		e.logger.Printf("SKIP: '%s' — destination exists, %s", event.FileName, conflict)
		return models.Result{
			Event: event, Success: true, Method: "skip",
			Conflict: conflict, Duration: time.Since(start),
		}
	}

	if event.DryRun {
		e.logger.Printf("DRY-RUN: would compress '%s' -> '%s'", event.SourcePath, gzPath)
		return models.Result{
			Event: event, Success: true, Method: "dry_run",
			Action: models.ActionCompress, Conflict: conflict, Duration: time.Since(start),
		}
	}

	n, err := e.compress(event.SourcePath, gzPath)
	if err != nil {
		return models.Result{Event: event, Error: err, Duration: time.Since(start)}
	}

	e.logger.Printf("COMPRESSED: '%s' -> '%s' [%d bytes]", event.FileName, gzPath, n)
	return models.Result{
		Event: event, Success: true, Method: "compress_gzip",
		BytesMoved: n, Action: models.ActionCompress,
		Conflict: conflict, Duration: time.Since(start),
	}
}

// compress writes srcPath to gzPath and deletes it once the archive is
// complete and on disk. Like a copy, it goes through a temp file so that
// gzPath never holds a partial archive.
func (e *Executor) compress(srcPath, gzPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(gzPath), 0o755); err != nil {
		return 0, err
	}
	src, err := mover.OpenSource(srcPath, true)
	if err != nil {
		return 0, err
	}
	defer src.Close()

	tmpPath := gzPath + models.TempSuffix
	e.ledger.Begin(models.PendingOp{Source: srcPath, Dest: gzPath, Temp: tmpPath})
	defer e.ledger.End(srcPath)

	n, err := writeGzip(src, tmpPath)
	if err == nil {
		err = os.Rename(tmpPath, gzPath)
	}
	if err != nil {
		os.Remove(tmpPath)
		return 0, err
	}

	// Delete original after successful compression
	return n, os.Remove(srcPath)
}

func writeGzip(src io.Reader, path string) (int64, error) {
	dst, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer dst.Close()

	gz := gzip.NewWriter(dst)
	n, err := io.Copy(gz, src)
	if err != nil {
		return 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, err
	}
	if err := dst.Sync(); err != nil {
		return 0, err
	}
	return n, dst.Close()
}

// resolveConflict checks if the destination exists and applies the conflict policy.
// Returns the (possibly modified) destination path, a description of the conflict,
// and whether to leave the source where it is.
func (e *Executor) resolveConflict(event models.FileEvent) (string, string, bool, error) {
	destPath := event.DestPath
	policy := event.Rule.EffectiveConflictPolicy()

	info, err := os.Stat(destPath)
	if os.IsNotExist(err) {
		return destPath, "", false, nil // no conflict
	}
	if err != nil {
		return "", "", false, fmt.Errorf("checking destination: %w", err)
	}

	switch policy {
	case models.ConflictSkip:
		return destPath, "skipped", true, nil

	case models.ConflictOverwrite:
		return destPath, "overwritten", false, nil

	case models.ConflictRename:
		newPath := findAvailableName(destPath)
		return newPath, fmt.Sprintf("renamed to %s", filepath.Base(newPath)), false, nil

	case models.ConflictKeepNewest:
		srcInfo, err := os.Stat(event.SourcePath)
		if err != nil {
			return "", "", false, fmt.Errorf("stat source for age comparison: %w", err)
		}
		if info.ModTime().After(srcInfo.ModTime()) {
			// Destination is newer — skip
			return destPath, "skipped (dest newer)", true, nil
		}
		return destPath, "overwritten (source newer)", false, nil

	default:
		return destPath, "overwritten", false, nil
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
