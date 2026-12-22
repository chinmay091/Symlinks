package pipeline

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"symlinks/internal/models"
	"symlinks/internal/store"
)

func write(t *testing.T, path, content string, modified time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

// tree describes every file below dir as "relative path=content", unpacking
// archives.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var files []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, _ := os.ReadFile(path)
		if f, err := os.Open(path); err == nil {
			if gz, err := gzip.NewReader(f); err == nil {
				data, _ = io.ReadAll(gz)
			}
			f.Close()
		}
		rel, _ := filepath.Rel(dir, path)
		files = append(files, fmt.Sprintf("%s=%s", filepath.ToSlash(rel), data))
		return nil
	})
	return strings.Join(files, " ")
}

// process runs events for path through a whole pipeline.
func process(t *testing.T, rule models.Rule, dryRun bool, ledger *store.Ledger, paths ...string) []models.Result {
	t.Helper()
	in := make(chan models.FileEvent, len(paths))
	for _, path := range paths {
		name := filepath.Base(path)
		in <- models.FileEvent{SourcePath: path, FileName: name, DestPath: filepath.Join(rule.Destination, name), Rule: rule}
	}
	close(in)

	var results []models.Result
	p := New(in, dryRun, ledger, log.New(io.Discard, "", 0))
	p.OnResult(func(r models.Result) { results = append(results, r) })
	p.Start(context.Background())
	<-p.done
	return results
}

func TestConflictModes(t *testing.T) {
	now := time.Now()
	older, newer := now.Add(-time.Hour), now.Add(time.Hour)
	type outcome struct {
		out    string // the destination folder afterwards; %s is the archive suffix
		stays  bool   // the source file is still there, even for a move
		dest   string // recorded in the audit log
		method string
	}
	replaced := outcome{out: "a.txt%s=INCOMING", dest: "a.txt%s"}
	skipped := outcome{out: "a.txt%s=EXISTING", stays: true, dest: "a.txt%s", method: "skip"}

	for _, tc := range []struct {
		policy   models.ConflictPolicy
		existing time.Time
		want     outcome
	}{
		{"", now, outcome{}}, // the default must be rename; filled in below
		{models.ConflictRename, now, outcome{}},
		{models.ConflictOverwrite, newer, replaced},
		{models.ConflictSkip, older, skipped},
		{models.ConflictKeepNewest, older, replaced},
		{models.ConflictKeepNewest, newer, skipped},
	} {
		for _, action := range []models.ActionType{models.ActionMove, models.ActionCopy, models.ActionCompress} {
			for _, dryRun := range []bool{false, true} {
				age := map[time.Time]string{older: "older", newer: "newer", now: "same age"}[tc.existing]
				t.Run(fmt.Sprintf("%s/policy=%s,existing is %s,dry=%v", action, tc.policy, age, dryRun), func(t *testing.T) {
					dir := t.TempDir()
					out := filepath.Join(dir, "out")
					suffix := ""
					if action == models.ActionCompress {
						suffix = ".gz"
					}
					want := tc.want
					if want.out == "" {
						want = outcome{out: "a.txt%[1]s=EXISTING a_1.txt=INCOMING", dest: "a_1.txt"}
						if suffix != "" {
							want = outcome{out: "a.txt%[1]s=EXISTING a.txt_1.gz=INCOMING", dest: "a.txt_1.gz"}
						}
					}
					fill := func(s string) string {
						if strings.Contains(s, "%") {
							return fmt.Sprintf(s, suffix)
						}
						return s
					}

					src := filepath.Join(dir, "in", "a.txt")
					write(t, src, "INCOMING", now)
					write(t, filepath.Join(out, "a.txt"+suffix), "EXISTING", tc.existing)
					before := tree(t, dir)

					rule := models.Rule{
						Source: filepath.Dir(src), Destination: out, OnConflict: tc.policy,
						Actions: []models.ActionConfig{{Type: action, Destination: out}},
					}
					results := process(t, rule, dryRun, store.NewLedger(nil), src)
					if len(results) != 1 || results[0].Error != nil {
						t.Fatalf("results = %+v", results)
					}
					if got := filepath.Base(results[0].Event.DestPath); got != fill(want.dest) {
						t.Errorf("recorded destination = %q, want %q", got, fill(want.dest))
					}
					if want.method != "" && results[0].Method != want.method {
						t.Errorf("method = %q, want %q", results[0].Method, want.method)
					}
					if dryRun {
						if after := tree(t, dir); after != before {
							t.Errorf("dry run changed files:\nbefore %s\nafter  %s", before, after)
						}
						return
					}
					if got := tree(t, out); got != fill(want.out) {
						t.Errorf("destination = %q, want %q", got, fill(want.out))
					}
					_, err := os.Stat(src)
					if stays := err == nil; stays != (want.stays || action == models.ActionCopy) {
						t.Errorf("source still there: %v", stays)
					}
				})
			}
		}
	}
}

func TestSameFileTwice(t *testing.T) {
	for _, action := range []models.ActionType{models.ActionMove, models.ActionCopy, models.ActionCompress} {
		t.Run(string(action), func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "in", "a.txt")
			write(t, src, "x", time.Now())
			rule := models.Rule{Source: filepath.Dir(src), Actions: []models.ActionConfig{{Type: action, Destination: filepath.Join(dir, "out")}}}
			if results := process(t, rule, false, store.NewLedger(nil), src, src, src); len(results) != 1 {
				t.Errorf("%d results for one file: %+v", len(results), results)
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, "out")); len(entries) != 1 {
				t.Errorf("destination has %v", entries)
			}
		})
	}
}

func TestEachActionUsesItsOwnDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "in", "a.txt")
	write(t, src, "x", time.Now())
	rule := models.Rule{Source: filepath.Dir(src), Destination: filepath.Join(dir, "docs"), Actions: []models.ActionConfig{
		{Type: models.ActionCopy, Destination: filepath.Join(dir, "backup")},
		{Type: models.ActionMove},
	}}
	process(t, rule, false, store.NewLedger(nil), src)
	if got, want := tree(t, dir), "backup/a.txt=x docs/a.txt=x"; got != want {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func TestFileBeingWrittenIsLeftAlone(t *testing.T) {
	for _, action := range []models.ActionType{models.ActionMove, models.ActionCopy, models.ActionCompress} {
		t.Run(string(action), func(t *testing.T) {
			dir := t.TempDir()
			src, out := filepath.Join(dir, "in", "a.txt"), filepath.Join(dir, "out")
			write(t, src, "half", time.Now())

			// A writer that allows everything, even renaming the file
			name, _ := windows.UTF16PtrFromString(src)
			writer, err := windows.CreateFile(name, windows.GENERIC_WRITE,
				windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			rule := models.Rule{Source: filepath.Dir(src), Actions: []models.ActionConfig{{Type: action, Destination: out}}}
			ledger := store.NewLedger(nil)
			if results := process(t, rule, false, ledger, src); len(results) != 0 {
				t.Errorf("busy file was reported: %+v", results)
			}
			if entries, _ := os.ReadDir(out); len(entries) != 0 {
				t.Errorf("busy file reached the destination: %v", entries)
			}
			windows.CloseHandle(writer)

			if results := process(t, rule, false, ledger, src); len(results) != 1 || !results[0].Success {
				t.Errorf("after closing: %+v", results)
			}
		})
	}
}
