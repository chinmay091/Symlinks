package store

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	_ "modernc.org/sqlite"

	"symlinks/internal/models"
)

// EventStore persists pipeline events to a SQLite database for
// querying and audit purposes.
type EventStore struct {
	db     *sql.DB
	logger *log.Logger
}

// Open creates or opens the SQLite database at the given path
// and ensures the schema exists.
func Open(dbPath string, logger *log.Logger) (*EventStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	// The executor and the result handler both write. SQLite allows one
	// writer at a time, so share a connection instead of failing as "busy".
	db.SetMaxOpenConns(1)

	// Enable WAL mode for concurrent read/write performance
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("enabling WAL mode: %w", err)
	}

	// Create schema
	if err := createSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating schema: %w", err)
	}

	return &EventStore{db: db, logger: logger}, nil
}

// Close closes the database connection.
func (s *EventStore) Close() error {
	return s.db.Close()
}

// Record inserts a pipeline result into the events table.
func (s *EventStore) Record(result models.Result) error {
	var errStr *string
	if result.Error != nil {
		e := result.Error.Error()
		errStr = &e
	}

	status := "success"
	if result.Error != nil {
		status = "error"
	} else if result.Method == "skip" {
		status = "skipped"
	} else if result.Method == "dry_run" {
		status = "dry_run"
	}

	_, err := s.db.Exec(`
		INSERT INTO events (
			timestamp, source_path, dest_path, file_name,
			action, method, status, error, hash,
			bytes, duration_ms, conflict
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		result.Event.Timestamp.UTC().Format(time.RFC3339),
		result.Event.SourcePath,
		result.Event.DestPath,
		result.Event.FileName,
		string(result.Action),
		result.Method,
		status,
		errStr,
		result.SourceHash,
		result.BytesMoved,
		result.Duration.Milliseconds(),
		result.Conflict,
	)
	if err != nil {
		return fmt.Errorf("inserting event: %w", err)
	}
	return nil
}

// Prune deletes events older than the given duration.
// Returns the number of deleted rows.
func (s *EventStore) Prune(olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan).UTC().Format(time.RFC3339)
	result, err := s.db.Exec("DELETE FROM events WHERE timestamp < ?", cutoff)
	if err != nil {
		return 0, fmt.Errorf("pruning events: %w", err)
	}
	return result.RowsAffected()
}

// StartPruner runs a background goroutine that periodically prunes
// old events. It stops when ctx is cancelled.
func (s *EventStore) StartPruner(ctx context.Context, maxAge time.Duration, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				deleted, err := s.Prune(maxAge)
				if err != nil {
					s.logger.Printf("prune error: %v", err)
				} else if deleted > 0 {
					s.logger.Printf("pruned %d old event(s)", deleted)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Count returns the total number of events in the database.
func (s *EventStore) Count() (int64, error) {
	var count int64
	err := s.db.QueryRow("SELECT COUNT(*) FROM events").Scan(&count)
	return count, err
}

// EventRow represents a single event row returned from a query.
type EventRow struct {
	ID         int64  `json:"id"`
	Timestamp  string `json:"timestamp"`
	SourcePath string `json:"source_path"`
	DestPath   string `json:"dest_path"`
	FileName   string `json:"file_name"`
	Action     string `json:"action"`
	Method     string `json:"method"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	Hash       string `json:"hash,omitempty"`
	Bytes      int64  `json:"bytes"`
	DurationMs int64  `json:"duration_ms"`
	Conflict   string `json:"conflict,omitempty"`
}

// Query returns events matching the given filters. All filters are
// optional — pass empty strings or zero values to skip a filter.
// Results are ordered newest-first, limited to `limit` rows.
func (s *EventStore) Query(since string, status string, limit int) ([]EventRow, error) {
	if limit <= 0 {
		limit = 100
	}

	query := "SELECT id, timestamp, source_path, dest_path, file_name, action, method, status, COALESCE(error,''), COALESCE(hash,''), bytes, duration_ms, COALESCE(conflict,'') FROM events WHERE 1=1"
	args := []interface{}{}

	if since != "" {
		query += " AND timestamp >= ?"
		args = append(args, since)
	}
	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}

	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying events: %w", err)
	}
	defer rows.Close()

	var results []EventRow
	for rows.Next() {
		var row EventRow
		if err := rows.Scan(&row.ID, &row.Timestamp, &row.SourcePath, &row.DestPath, &row.FileName, &row.Action, &row.Method, &row.Status, &row.Error, &row.Hash, &row.Bytes, &row.DurationMs, &row.Conflict); err != nil {
			return nil, fmt.Errorf("scanning event row: %w", err)
		}
		results = append(results, row)
	}
	return results, rows.Err()
}

func createSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS events (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp   TEXT    NOT NULL,
			source_path TEXT    NOT NULL,
			dest_path   TEXT    NOT NULL,
			file_name   TEXT    NOT NULL,
			action      TEXT    NOT NULL,
			method      TEXT    NOT NULL,
			status      TEXT    NOT NULL,
			error       TEXT,
			hash        TEXT,
			bytes       INTEGER DEFAULT 0,
			duration_ms INTEGER DEFAULT 0,
			conflict    TEXT DEFAULT ''
		);

		CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events(timestamp);
		CREATE INDEX IF NOT EXISTS idx_events_status    ON events(status);
		CREATE INDEX IF NOT EXISTS idx_events_file_name ON events(file_name);

		CREATE TABLE IF NOT EXISTS pending_ops (
			source_path TEXT PRIMARY KEY,
			dest_path   TEXT    NOT NULL,
			temp_path   TEXT    NOT NULL,
			move        INTEGER NOT NULL
		);

		CREATE TABLE IF NOT EXISTS copied (
			key      TEXT    PRIMARY KEY,
			size     INTEGER NOT NULL,
			mod_time INTEGER NOT NULL
		);
	`)
	return err
}
