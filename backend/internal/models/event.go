package models

import "time"

// FileEvent represents a filesystem event flowing through the pipeline.
// It is created by the watcher, annotated by the matcher/transformer,
// and acted on by the executor.
type FileEvent struct {
	SourcePath  string    // full path of the source file
	DestPath    string    // full path of the destination (may be updated by transformer)
	FileName    string    // base file name (may be updated by rename action)
	Rule        Rule      // the rule that matched
	Timestamp   time.Time // when the event occurred
	FileSize    int64     // size of the source file in bytes
	FileModTime time.Time // last modification time of the source file
	DryRun      bool      // if true, executor logs but doesn't act
}

// TempSuffix marks a file that is still being written to a destination.
// Rules never match it.
const TempSuffix = ".symlinks-tmp"

// PendingOp is a copy that has started but not finished. It is journaled so
// that a restart can finish or undo it.
type PendingOp struct {
	Source string
	Dest   string
	Temp   string
	Move   bool // the source is deleted once the copy is verified
}

// Result tracks the outcome of processing a FileEvent.
type Result struct {
	Event       FileEvent
	Success     bool
	Error       error
	SourceHash  string        // SHA-256 of source (only for copy+verify)
	DestHash    string        // SHA-256 of destination (only for copy+verify)
	Duration    time.Duration // how long the move took
	Method      string        // "rename", "copy_verify", "compress", "skip", "dry_run"
	BytesMoved  int64         // bytes transferred
	Action      ActionType    // which action was performed
	Conflict    string        // conflict resolution applied, if any
}
