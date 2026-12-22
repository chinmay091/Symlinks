package store

import (
	"os"
	"strings"
	"sync"

	"symlinks/internal/models"
)

// Ledger remembers what the daemon has done with files that are still in
// their source folder, so that scanning the folder again doesn't repeat it.
//
// Skipped, failed and previewed files are remembered until the file changes,
// the rules are reloaded or the daemon restarts. Copied files and unfinished
// copies are also kept in SQLite. Without a store everything still works, but
// a restart copies files again and cannot finish an interrupted move.
type Ledger struct {
	store *EventStore // may be nil

	mu   sync.Mutex
	seen map[string]version
}

// version tells one version of a file from the next.
type version struct {
	size    int64
	modTime int64
}

// NewLedger creates a Ledger. eventStore may be nil.
func NewLedger(eventStore *EventStore) *Ledger {
	return &Ledger{store: eventStore, seen: make(map[string]version)}
}

func ledgerKey(path string, rule models.Rule) string {
	return strings.ToLower(path + "|" + strings.Join(rule.Destinations(), "|"))
}

func versionOf(info os.FileInfo) version {
	return version{size: info.Size(), modTime: info.ModTime().UnixNano()}
}

// Handled reports whether this version of the file was already dealt with.
func (l *Ledger) Handled(path string, rule models.Rule, info os.FileInfo) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	key := ledgerKey(path, rule)
	if seen, ok := l.seen[key]; ok {
		return seen == versionOf(info)
	}
	if l.store == nil || !rule.Has(models.ActionCopy) {
		return false
	}
	var copied version
	err := l.store.db.QueryRow("SELECT size, mod_time FROM copied WHERE key = ?", key).
		Scan(&copied.size, &copied.modTime)
	if err != nil {
		return false
	}
	l.seen[key] = copied
	return copied == versionOf(info)
}

// MarkHandled records that this version of the file was dealt with. copied
// makes that survive a restart.
func (l *Ledger) MarkHandled(path string, rule models.Rule, info os.FileInfo, copied bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	key, v := ledgerKey(path, rule), versionOf(info)
	l.seen[key] = v
	if copied && l.store != nil {
		l.exec("INSERT OR REPLACE INTO copied (key, size, mod_time) VALUES (?, ?, ?)", key, v.size, v.modTime)
	}
}

// Forget drops everything that isn't stored, so that changed rules get a
// fresh look at files that were skipped or failed.
func (l *Ledger) Forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.seen)
}

// Begin, End and Pending implement mover.Journal.

func (l *Ledger) Begin(op models.PendingOp) {
	if l.store != nil {
		l.exec("INSERT OR REPLACE INTO pending_ops (source_path, dest_path, temp_path, move) VALUES (?, ?, ?, ?)",
			op.Source, op.Dest, op.Temp, op.Move)
	}
}

func (l *Ledger) End(source string) {
	if l.store != nil {
		l.exec("DELETE FROM pending_ops WHERE source_path = ?", source)
	}
}

func (l *Ledger) Pending() []models.PendingOp {
	if l.store == nil {
		return nil
	}
	rows, err := l.store.db.Query("SELECT source_path, dest_path, temp_path, move FROM pending_ops")
	if err != nil {
		l.store.logger.Printf("store error: reading unfinished copies: %v", err)
		return nil
	}
	defer rows.Close()

	var ops []models.PendingOp
	for rows.Next() {
		var op models.PendingOp
		if err := rows.Scan(&op.Source, &op.Dest, &op.Temp, &op.Move); err != nil {
			l.store.logger.Printf("store error: reading unfinished copies: %v", err)
			continue
		}
		ops = append(ops, op)
	}
	return ops
}

// exec logs failures instead of returning them: losing a record costs a
// repeated copy at worst, which is better than not filing the file.
func (l *Ledger) exec(query string, args ...any) {
	if _, err := l.store.db.Exec(query, args...); err != nil {
		l.store.logger.Printf("store error: %v", err)
	}
}
