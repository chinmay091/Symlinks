package store

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"symlinks/internal/models"
)

func TestLedger(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stat := func() os.FileInfo {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	open := func() (*EventStore, *Ledger) {
		s, err := Open(filepath.Join(dir, "test.db"), log.New(io.Discard, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		return s, NewLedger(s)
	}
	move := models.Rule{Source: dir, Destination: "out"}
	copyRule := models.Rule{Source: dir, Destination: "out", Actions: []models.ActionConfig{{Type: models.ActionCopy}}}
	copyElsewhere := copyRule
	copyElsewhere.Destination = "elsewhere"

	s, ledger := open()
	if ledger.Handled(file, copyRule, stat()) {
		t.Fatal("new file is already handled")
	}
	ledger.MarkHandled(file, move, stat(), false)
	ledger.MarkHandled(file, copyRule, stat(), true)
	if !ledger.Handled(file, move, stat()) || !ledger.Handled(file, copyRule, stat()) {
		t.Fatal("handled file was forgotten")
	}
	if ledger.Handled(file, copyElsewhere, stat()) {
		t.Fatal("a copy to one folder counted as a copy to another")
	}
	ledger.Begin(models.PendingOp{Source: "a", Dest: "b", Temp: "c", Move: true})
	ledger.Begin(models.PendingOp{Source: "d", Dest: "e", Temp: "f"})
	ledger.End("d")
	s.Close()

	// After a restart only copies and unfinished work are remembered
	s, ledger = open()
	defer s.Close()
	if ledger.Handled(file, move, stat()) {
		t.Fatal("skipped or failed file was remembered across a restart")
	}
	if !ledger.Handled(file, copyRule, stat()) {
		t.Fatal("copied file was forgotten by a restart")
	}
	if got := ledger.Pending(); len(got) != 1 || got[0] != (models.PendingOp{Source: "a", Dest: "b", Temp: "c", Move: true}) {
		t.Fatalf("pending = %+v", got)
	}

	// A changed file is a new file
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	if ledger.Handled(file, copyRule, stat()) {
		t.Fatal("changed file still counts as copied")
	}
}
