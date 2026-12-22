package mover

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"symlinks/internal/hasher"
	"symlinks/internal/models"
)

// MoveResult contains details about a completed file move operation.
type MoveResult struct {
	Method      string        // "rename", "copy_verify" or "copy"
	SourceHash  string        // SHA-256 of source (not for rename)
	DestHash    string        // SHA-256 of destination (not for rename)
	BytesCopied int64         // bytes transferred (not for rename)
	Duration    time.Duration // how long the operation took
}

// Journal records copies in progress so that Recover can finish or undo
// them after a crash.
type Journal interface {
	Begin(op models.PendingOp)
	End(source string)
	Pending() []models.PendingOp
}

// Replaced by tests: rename to act as if the paths were on different drives,
// reached to stop the process part-way through a copy.
var (
	rename  = os.Rename
	reached = func(stage string) {}
)

// Move moves a file from src to dst with integrity verification.
// It first attempts os.Rename (atomic, same-filesystem). If src and dst are
// on different filesystems, it falls back to copy+verify+delete. It returns
// ErrBusy if another program is using the file.
func Move(src, dst string, j Journal) (*MoveResult, error) {
	start := time.Now()

	// Ensure source exists
	if _, err := os.Stat(src); err != nil {
		return nil, fmt.Errorf("source file not found: %w", err)
	}

	// Ensure destination directory exists
	destDir := filepath.Dir(dst)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating destination directory: %w", err)
	}

	// Fast path: os.Rename (atomic, same filesystem)
	err := rename(src, dst)
	if err == nil {
		return &MoveResult{
			Method:   "rename",
			Duration: time.Since(start),
		}, nil
	}
	if !errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
		return nil, fmt.Errorf("renaming file: %w", busyOr(err, dst))
	}

	// Slow path: cross-filesystem copy + verify + delete
	return copyVerify(src, dst, true, j, start)
}

// Copy copies src to dst with the same guarantees as a cross-filesystem
// Move, but leaves src in place.
func Copy(src, dst string, j Journal) (*MoveResult, error) {
	start := time.Now()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, fmt.Errorf("creating destination directory: %w", err)
	}
	return copyVerify(src, dst, false, j, start)
}

// copyVerify copies src to a temp file beside dst, verifies it, and only then
// puts it in place of dst: hash and copy → hash temp → compare → rename temp
// → delete source (if removeSrc). An existing dst is untouched until the new
// content is verified, and src cannot be written to in the meantime.
func copyVerify(src, dst string, removeSrc bool, j Journal, start time.Time) (*MoveResult, error) {
	in, err := OpenSource(src, removeSrc)
	if err != nil {
		return nil, fmt.Errorf("opening source: %w", err)
	}
	defer in.Close()

	tmpPath := dst + models.TempSuffix
	j.Begin(models.PendingOp{Source: src, Dest: dst, Temp: tmpPath, Move: removeSrc})

	result, err := copyToTemp(in, tmpPath)
	if err == nil {
		reached("verified")
		if err = rename(tmpPath, dst); err != nil {
			err = fmt.Errorf("renaming temp file: %w", busyOr(err, dst))
		}
	}
	if err != nil {
		os.Remove(tmpPath) // clean up partial temp file
		j.End(src)
		return nil, err
	}
	reached("renamed")

	if removeSrc {
		// Verified — safe to delete source. If this fails the journal entry
		// stays, so the next start finishes the move.
		if err := os.Remove(src); err != nil {
			return nil, fmt.Errorf("removing source after verified copy: %w", err)
		}
		result.Method = "copy_verify"
	}
	j.End(src)

	result.Duration = time.Since(start)
	return result, nil
}

// copyToTemp copies in to tmpPath, keeping its modification time, and checks
// that what reached the disk has the same SHA-256 as what was read.
func copyToTemp(in *os.File, tmpPath string) (*MoveResult, error) {
	info, err := in.Stat()
	if err != nil {
		return nil, fmt.Errorf("reading source details: %w", err)
	}

	tmp, err := os.Create(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("creating destination: %w", err)
	}
	defer tmp.Close()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err != nil {
		return nil, fmt.Errorf("copying bytes: %w", err)
	}

	// Flush to disk
	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("syncing destination: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("closing destination: %w", err)
	}
	if err := os.Chtimes(tmpPath, time.Time{}, info.ModTime()); err != nil {
		return nil, fmt.Errorf("keeping modification time: %w", err)
	}
	reached("copied")

	srcHash := fmt.Sprintf("%x", h.Sum(nil))
	dstHash, err := hasher.SHA256File(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("hashing destination: %w", err)
	}
	if srcHash != dstHash {
		return nil, fmt.Errorf(
			"integrity check failed: source hash %s != destination hash %s",
			srcHash, dstHash,
		)
	}
	return &MoveResult{Method: "copy", SourceHash: srcHash, DestHash: dstHash, BytesCopied: n}, nil
}

// Recover cleans up after copies that a crash interrupted. A move whose
// destination already holds the verified content is finished by deleting the
// source. Otherwise, if the source is still there, it is complete, so the
// partial file is removed and the next scan starts the file again.
func Recover(j Journal, logger *log.Logger) {
	for _, op := range j.Pending() {
		// After a power cut the source can be gone without the rename having
		// reached the other drive. The temp file is then the only copy.
		if _, err := os.Stat(op.Source); op.Move && errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(op.Temp); err == nil {
				logger.Printf("RECOVER: '%s' is gone, keeping its copy '%s'", op.Source, op.Temp)
			}
			j.End(op.Source)
			continue
		}
		os.Remove(op.Temp)
		if op.Move && sameContent(op.Source, op.Dest) {
			if err := os.Remove(op.Source); err != nil {
				logger.Printf("RECOVER: could not finish moving '%s': %v", op.Source, err)
				continue // keep the entry and try again on the next start
			}
			logger.Printf("RECOVER: finished moving '%s' -> '%s'", op.Source, op.Dest)
		} else {
			logger.Printf("RECOVER: cleaned up interrupted copy of '%s'", op.Source)
		}
		j.End(op.Source)
	}
}

func sameContent(a, b string) bool {
	hashA, errA := hasher.SHA256File(a)
	hashB, errB := hasher.SHA256File(b)
	return errA == nil && errB == nil && hashA == hashB
}
