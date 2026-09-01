package mover

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"symlinks/internal/hasher"
)

// MoveResult contains details about a completed file move operation.
type MoveResult struct {
	Method      string        // "rename" or "copy_verify"
	SourceHash  string        // SHA-256 of source (only for copy_verify)
	DestHash    string        // SHA-256 of destination (only for copy_verify)
	BytesCopied int64         // bytes transferred (only for copy_verify)
	Duration    time.Duration // how long the operation took
}

// Move moves a file from src to dst with integrity verification.
// It first attempts os.Rename (atomic, same-filesystem). If that
// fails (typically cross-filesystem), it falls back to copy+verify+delete:
// hash source → copy bytes to temp file → rename temp → hash destination
// → compare → delete source.
func Move(src, dst string) (*MoveResult, error) {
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
	if err := os.Rename(src, dst); err == nil {
		return &MoveResult{
			Method:   "rename",
			Duration: time.Since(start),
		}, nil
	}

	// Slow path: cross-filesystem copy + verify + delete
	return copyVerifyDelete(src, dst, start)
}

// copyVerifyDelete performs a verified file copy across filesystems:
// hash source → copy to temp → rename temp → hash dest → compare → delete source.
func copyVerifyDelete(src, dst string, start time.Time) (*MoveResult, error) {
	// Hash source before copy
	srcHash, err := hasher.SHA256File(src)
	if err != nil {
		return nil, fmt.Errorf("hashing source: %w", err)
	}

	// Copy to temp file in destination directory
	tmpPath := dst + ".tmp"
	bytesCopied, err := copyFile(src, tmpPath)
	if err != nil {
		os.Remove(tmpPath) // clean up partial temp file
		return nil, fmt.Errorf("copying file: %w", err)
	}

	// Rename temp to final destination
	if err := os.Rename(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return nil, fmt.Errorf("renaming temp file: %w", err)
	}

	// Hash destination and verify
	dstHash, err := hasher.SHA256File(dst)
	if err != nil {
		os.Remove(dst)
		return nil, fmt.Errorf("hashing destination: %w", err)
	}

	if srcHash != dstHash {
		os.Remove(dst)
		return nil, fmt.Errorf(
			"integrity check failed: source hash %s != destination hash %s",
			srcHash, dstHash,
		)
	}

	// Verified — safe to delete source
	if err := os.Remove(src); err != nil {
		return nil, fmt.Errorf("removing source after verified copy: %w", err)
	}

	return &MoveResult{
		Method:      "copy_verify",
		SourceHash:  srcHash,
		DestHash:    dstHash,
		BytesCopied: bytesCopied,
		Duration:    time.Since(start),
	}, nil
}

// copyFile copies src to dst and returns bytes written.
func copyFile(src, dst string) (int64, error) {
	srcFile, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("opening source: %w", err)
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return 0, fmt.Errorf("creating destination: %w", err)
	}
	defer dstFile.Close()

	n, err := io.Copy(dstFile, srcFile)
	if err != nil {
		return 0, fmt.Errorf("copying bytes: %w", err)
	}

	// Flush to disk
	if err := dstFile.Sync(); err != nil {
		return 0, fmt.Errorf("syncing destination: %w", err)
	}

	return n, nil
}
