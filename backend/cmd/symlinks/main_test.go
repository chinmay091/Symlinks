package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"symlinks/internal/models"
	"symlinks/internal/notify"
	"symlinks/internal/store"
)

const (
	testCooldown = 100 * time.Millisecond
	testScan     = 300 * time.Millisecond
	// long enough for several scans to do something they shouldn't
	settle = 5 * testScan
)

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// folders returns a base folder for the daemon with a source and a
// destination folder in it.
func folders(t *testing.T) (base, src, dst string) {
	t.Helper()
	t.Parallel()
	base = t.TempDir()
	src, dst = filepath.Join(base, "src"), filepath.Join(base, "dst")
	for _, dir := range []string{src, dst} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return base, src, dst
}

func writeRules(t *testing.T, base string, ruleList ...models.Rule) {
	t.Helper()
	data, err := json.Marshal(ruleList)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, rulesFile), string(data))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// startDaemon runs the whole daemon with short intervals and no desktop
// notifications. stop shuts it down and fails the test if that takes long.
func startDaemon(t *testing.T, base string, dryRun bool) (stop func()) {
	t.Helper()
	output := &logBuffer{}
	logger := log.New(output, "", log.Lmicroseconds)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runDaemon(ctx, daemonConfig{
			baseDir: base, dryRun: dryRun, cooldown: testCooldown, scanInterval: testScan,
			apiAddr: "localhost:0", notifier: notify.New(notify.NotifyConfig{}, logger),
		}, logger)
	}()

	t.Cleanup(func() { // after stop, as cleanups run last to first
		if t.Failed() {
			log := output.buf.String()
			t.Logf("daemon log (end):\n%s", log[max(0, len(log)-4000):])
		}
	})

	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-stopped:
			case <-time.After(15 * time.Second):
				t.Error("daemon did not shut down")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func tree(dir string) string {
	var files []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			data, _ := os.ReadFile(path)
			files = append(files, filepath.ToSlash(rel)+"="+string(data))
		}
		return nil
	})
	return strings.Join(files, " ")
}

// expect waits until dir holds exactly want.
func expect(t *testing.T, dir, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for tree(dir) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s has %q, want %q", filepath.Base(dir), tree(dir), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// expectStays is expect, and checks that later scans don't change anything.
func expectStays(t *testing.T, dir, want string) {
	t.Helper()
	expect(t, dir, want)
	time.Sleep(settle)
	expect(t, dir, want)
}

func history(t *testing.T, base string) []store.EventRow {
	t.Helper()
	s, err := store.Open(filepath.Join(base, dbFile), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.Query("", "", 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func action(a models.ActionType) []models.ActionConfig { return []models.ActionConfig{{Type: a}} }

func TestFilesAlreadyThereAreFiled(t *testing.T) {
	base, src, dst := folders(t)
	if err := os.Mkdir(filepath.Join(src, "project"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "a.txt"), "a")
	write(t, filepath.Join(src, "project", "keep.txt"), "k")
	writeRules(t, base, models.Rule{Source: src, Destination: dst})
	startDaemon(t, base, false)
	expect(t, dst, "a.txt=a")
	expectStays(t, src, "project/keep.txt=k") // the rule isn't recursive
}

func TestFileLeftByShutdownIsFiledOnRestart(t *testing.T) {
	base, src, dst := folders(t)
	writeRules(t, base, models.Rule{Source: src, Destination: dst})
	stop := startDaemon(t, base, false)
	time.Sleep(settle)
	for i := range 50 {
		write(t, filepath.Join(src, fmt.Sprintf("%02d.txt", i)), "x")
	}
	stop() // while they are waiting out their cooldown
	startDaemon(t, base, false)
	expect(t, src, "")
	if entries, _ := os.ReadDir(dst); len(entries) != 50 {
		t.Fatalf("%d files arrived, want 50", len(entries))
	}
}

func TestAddedSourceIsFiled(t *testing.T) {
	base, src, dst := folders(t)
	added := filepath.Join(base, "added")
	os.Mkdir(added, 0o755)
	write(t, filepath.Join(added, "there.txt"), "x")
	writeRules(t, base, models.Rule{Source: src, Destination: dst})
	startDaemon(t, base, false)
	time.Sleep(settle)
	writeRules(t, base, models.Rule{Source: src, Destination: dst}, models.Rule{Source: added, Destination: dst})
	expect(t, dst, "there.txt=x")
}

func TestDestinationInsideSource(t *testing.T) {
	for _, recursive := range []bool{false, true} {
		t.Run(fmt.Sprintf("recursive=%v", recursive), func(t *testing.T) {
			base, src, _ := folders(t)
			writeRules(t, base, models.Rule{Source: src, Destination: filepath.Join(src, "PDFs"), Recursive: recursive})
			startDaemon(t, base, false)
			write(t, filepath.Join(src, "a.pdf"), "x")
			expectStays(t, src, "PDFs/a.pdf=x")
		})
	}
}

func TestCompressInPlaceHappensOnce(t *testing.T) {
	base, src, _ := folders(t)
	writeRules(t, base, models.Rule{Source: src, Actions: action(models.ActionCompress)})
	startDaemon(t, base, false)
	write(t, filepath.Join(src, "a.txt"), "x")
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, _ := os.ReadDir(src)
		if len(entries) == 1 && entries[0].Name() == "a.txt.gz" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("source has %v", entries)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(settle)
	if entries, _ := os.ReadDir(src); len(entries) != 1 || entries[0].Name() != "a.txt.gz" {
		t.Fatalf("source has %v", entries)
	}
}

func TestCopyHappensOncePerVersion(t *testing.T) {
	base, src, dst := folders(t)
	writeRules(t, base, models.Rule{Source: src, Destination: dst, Actions: action(models.ActionCopy)})
	stop := startDaemon(t, base, false)
	write(t, filepath.Join(src, "a.txt"), "one")
	expectStays(t, dst, "a.txt=one")

	stop()
	startDaemon(t, base, false)
	expectStays(t, dst, "a.txt=one")

	write(t, filepath.Join(src, "a.txt"), "two!")
	expectStays(t, dst, "a.txt=one a_1.txt=two!")
}

func TestSkippedFileIsReportedOnceUntilRulesChange(t *testing.T) {
	base, src, dst := folders(t)
	write(t, filepath.Join(src, "a.txt"), "new")
	write(t, filepath.Join(dst, "a.txt"), "old")
	writeRules(t, base, models.Rule{Source: src, Destination: dst, OnConflict: models.ConflictSkip})
	stop := startDaemon(t, base, false)
	time.Sleep(2 * settle)
	writeRules(t, base, models.Rule{Source: src, Destination: dst})
	expect(t, dst, "a.txt=old a_1.txt=new")
	stop()
	if rows := history(t, base); len(rows) != 2 || rows[1].Status != "skipped" || filepath.Base(rows[0].DestPath) != "a_1.txt" {
		t.Fatalf("history = %+v, want one skip and then one move to a_1.txt", rows)
	}
}

func TestOlderThanMinutes(t *testing.T) {
	base, src, dst := folders(t)
	writeRules(t, base, models.Rule{Source: src, Destination: dst, Match: &models.MatchConfig{OlderThanMinutes: 1}})
	path := filepath.Join(src, "a.txt")
	write(t, path, "x")
	almost := time.Now().Add(-50 * time.Second)
	if err := os.Chtimes(path, almost, almost); err != nil {
		t.Fatal(err)
	}
	startDaemon(t, base, false)
	time.Sleep(time.Second)
	expect(t, src, "a.txt=x") // 51 seconds old
	expect(t, dst, "a.txt=x") // once it is a minute old
}

func TestBusyFileIsFiledOnceItIsClosed(t *testing.T) {
	base, src, dst := folders(t)
	writeRules(t, base, models.Rule{Source: src, Destination: dst})
	startDaemon(t, base, false)
	f, err := os.Create(filepath.Join(src, "download.bin"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 { // a slow download that pauses for longer than the cooldown
		fmt.Fprintf(f, "part%d ", i)
		time.Sleep(settle)
		expect(t, dst, "")
	}
	f.Close()
	expectStays(t, dst, "download.bin=part0 part1 part2 ")
}

func TestOwnAndSystemFilesStay(t *testing.T) {
	t.Parallel()
	base, dst := t.TempDir(), t.TempDir() // the daemon lives in the source folder
	writeRules(t, base, models.Rule{Source: base, Destination: dst})
	ini := filepath.Join(base, "desktop.ini")
	write(t, ini, "x")
	name, _ := syscall.UTF16PtrFromString(ini)
	if err := syscall.SetFileAttributes(name, syscall.FILE_ATTRIBUTE_SYSTEM); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "a.txt"), "x")
	startDaemon(t, base, false)
	expectStays(t, dst, "a.txt=x")
	for _, file := range []string{rulesFile, dbFile, "desktop.ini"} {
		if _, err := os.Stat(filepath.Join(base, file)); err != nil {
			t.Errorf("%s is gone", file)
		}
	}
}

// The states a crash can leave behind; mover.TestCrash produces them for real.
func TestRestartAfterCrash(t *testing.T) {
	for name, arrived := range map[string]bool{"before the copy was in place": false, "before the source was deleted": true} {
		t.Run(name, func(t *testing.T) {
			base, src, dst := folders(t)
			write(t, filepath.Join(src, "a.txt"), "INCOMING")
			write(t, filepath.Join(dst, "a.txt"), "PREVIOUS")
			target := filepath.Join(dst, "a_1.txt")
			if arrived {
				write(t, target, "INCOMING")
			} else {
				write(t, target+models.TempSuffix, "INCO")
			}
			s, err := store.Open(filepath.Join(base, dbFile), log.New(io.Discard, "", 0))
			if err != nil {
				t.Fatal(err)
			}
			store.NewLedger(s).Begin(models.PendingOp{
				Source: filepath.Join(src, "a.txt"), Dest: target, Temp: target + models.TempSuffix, Move: true,
			})
			s.Close()

			writeRules(t, base, models.Rule{Source: src, Destination: dst})
			startDaemon(t, base, false)
			expectStays(t, dst, "a.txt=PREVIOUS a_1.txt=INCOMING")
			expect(t, src, "")
		})
	}
}

func TestReloadWhileFilesArrive(t *testing.T) {
	for kind, files := range map[models.ActionType]int{models.ActionMove: 3000, models.ActionCopy: 400} {
		t.Run(string(kind), func(t *testing.T) {
			base, src, dst := folders(t)
			rule := models.Rule{Source: src, Destination: dst, Actions: action(kind)}
			writeRules(t, base, rule)
			stop := startDaemon(t, base, false)

			written := make(chan struct{})
			go func() {
				defer close(written)
				for i := range files {
					write(t, filepath.Join(src, fmt.Sprintf("%04d.txt", i)), "x")
					time.Sleep(4 * time.Second / time.Duration(files))
				}
			}()
			reloads := 0
			for done := false; !done; reloads++ {
				writeRules(t, base, rule, models.Rule{Source: base, Destination: dst, AllowedExtensions: []string{fmt.Sprintf(".none%d", reloads)}})
				select {
				case <-written:
					done = true
				case <-time.After(700 * time.Millisecond): // rules.json has its own 500ms cooldown
				}
			}

			// How fast files arrive depends on the machine, so only give up
			// when they stop arriving
			arrived, progress := 0, time.Now()
			for arrived < files && time.Since(progress) < 20*time.Second {
				if entries, _ := os.ReadDir(dst); len(entries) > arrived {
					arrived, progress = len(entries), time.Now()
				}
				time.Sleep(50 * time.Millisecond)
			}
			time.Sleep(settle)
			stop()

			handled := make(map[string]int)
			for _, row := range history(t, base) {
				handled[row.FileName]++
				if row.Status != "success" || row.Conflict != "" {
					t.Errorf("unexpected: %+v", row)
				}
			}
			entries, _ := os.ReadDir(dst)
			left, _ := os.ReadDir(src)
			t.Logf("%d files, %d rule changes: %d handled, %d in destination, %d in source", files, reloads, len(handled), len(entries), len(left))
			if len(handled) != files || len(entries) != files {
				t.Errorf("want %d", files)
			}
			for name, n := range handled {
				if n != 1 {
					t.Errorf("%s was handled %d times", name, n)
				}
			}
		})
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	base, src, dst := folders(t)
	write(t, filepath.Join(src, "a.txt"), "x")
	write(t, filepath.Join(src, "b.log"), "x")
	write(t, filepath.Join(src, "c.csv"), "x")
	write(t, filepath.Join(dst, "a.txt"), "old")
	// An interrupted move, which a real start would finish by deleting b.log
	write(t, filepath.Join(dst, "b.log"), "x")
	s, err := store.Open(filepath.Join(base, dbFile), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	store.NewLedger(s).Begin(models.PendingOp{Source: filepath.Join(src, "b.log"), Dest: filepath.Join(dst, "b.log"), Temp: "none", Move: true})
	s.Close()

	writeRules(t, base,
		models.Rule{Source: src, Destination: dst, AllowedExtensions: []string{".txt"}, OnConflict: models.ConflictOverwrite},
		models.Rule{Source: src, Destination: filepath.Join(dst, "new"), AllowedExtensions: []string{".log"}, Actions: action(models.ActionCopy)},
		models.Rule{Source: src, AllowedExtensions: []string{".csv"}, Actions: action(models.ActionCompress)},
	)
	beforeSrc, beforeDst := tree(src), tree(dst)
	stop := startDaemon(t, base, true)
	time.Sleep(2 * settle)
	stop()
	if tree(src) != beforeSrc || tree(dst) != beforeDst {
		t.Errorf("source: %q → %q, destination: %q → %q", beforeSrc, tree(src), beforeDst, tree(dst))
	}
	if _, err := os.Stat(filepath.Join(dst, "new")); err == nil {
		t.Error("a folder was created")
	}
	if rows := history(t, base); len(rows) != 3 {
		t.Errorf("%d previews, want one for each of the 3 files: %+v", len(rows), rows)
	}
}
