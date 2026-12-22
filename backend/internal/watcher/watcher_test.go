package watcher

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"symlinks/internal/models"
)

const cooldown = 50 * time.Millisecond

func newWatcher(t *testing.T, bufferSize int, ruleList ...models.Rule) *Watcher {
	t.Helper()
	w, err := New(ruleList, cooldown, bufferSize, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// start runs w until the test ends or stop is called, and returns once its
// watches are set up.
func start(t *testing.T, w *Watcher) (stop func()) {
	t.Helper()
	ready, stopped := make(chan struct{}, 1), make(chan struct{})
	w.OnMissed = func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { w.Start(ctx); close(stopped) }()
	<-ready
	stop = func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Error("watcher did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func touch(t *testing.T, elem ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(elem...), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// collect counts events per file name until want files were seen, then a
// little longer to catch files that are dispatched twice.
func collect(t *testing.T, w *Watcher, want int) map[string]int {
	t.Helper()
	seen := make(map[string]int)
	deadline := time.After(30 * time.Second)
	for len(seen) < want {
		select {
		case event := <-w.Events():
			seen[event.FileName]++
		case <-deadline:
			t.Fatalf("saw %d of %d files", len(seen), want)
		}
	}
	extra := time.After(10 * cooldown)
	for {
		select {
		case event := <-w.Events():
			seen[event.FileName]++
		case <-extra:
			return seen
		}
	}
}

// No scanner is involved here, so an event lost to a reload stays lost. The
// files are moved in complete, which causes one event each. Writing them there
// causes several, and on a busy machine those can be a cooldown apart.
func TestReloadDropsNoEvents(t *testing.T) {
	src, other, outside := t.TempDir(), t.TempDir(), t.TempDir()
	rule := models.Rule{Source: src, Destination: "out"}
	w := newWatcher(t, 100, rule)
	start(t, w)

	const files = 3000
	written := make(chan struct{})
	go func() {
		defer close(written)
		for i := range files {
			name := fmt.Sprintf("%d.txt", i)
			touch(t, outside, name)
			if err := os.Rename(filepath.Join(outside, name), filepath.Join(src, name)); err != nil {
				t.Error(err)
			}
		}
	}()
	reloads := make(chan int)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-written:
				reloads <- n
				return
			default:
				w.UpdateRules([]models.Rule{rule, {Source: other, Destination: fmt.Sprint(n)}})
				w.UpdateRules([]models.Rule{rule})
			}
		}
	}()

	seen := collect(t, w, files)
	t.Logf("%d files, %d reloads while they were written", len(seen), 2*<-reloads)
	for name, n := range seen {
		if n != 1 {
			t.Errorf("%s was dispatched %d times", name, n)
		}
	}
}

func TestReloadChangesWatchedFolders(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	w := newWatcher(t, 10, models.Rule{Source: first, Destination: "out"})
	start(t, w)
	w.UpdateRules([]models.Rule{{Source: second, Destination: "out"}})
	touch(t, first, "old.txt")
	touch(t, second, "new.txt")
	if seen := collect(t, w, 1); seen["new.txt"] != 1 || len(seen) != 1 {
		t.Fatalf("seen = %v, want only new.txt", seen)
	}
}

// The watcher watches no folder, as if Windows dropped every notification.
func TestScannerFindsMissedFiles(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(t, src, "before.txt")
	touch(t, src, "sub", "deeper", "nested.txt")

	for _, recursive := range []bool{false, true} {
		t.Run(fmt.Sprintf("recursive=%v", recursive), func(t *testing.T) {
			ruleList := []models.Rule{{Source: src, Destination: "out", Recursive: recursive}}
			w := newWatcher(t, 100)
			start(t, w)
			w.rules.Store(&ruleList)         // without setting up watches
			offered := make(map[string]bool) // stands in for the ledger
			s := NewScanner(func() []models.Rule { return ruleList }, func(path string, _ fs.FileInfo) {
				if !offered[path] {
					offered[path] = true
					w.Submit(path)
				}
			}, 100*time.Millisecond, log.New(io.Discard, "", 0))
			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			go func() { s.Run(ctx); close(stopped) }()
			defer func() { cancel(); <-stopped }()

			want := map[bool]int{false: 1, true: 2}[recursive]
			if seen := collect(t, w, want); len(seen) != want || seen["before.txt"] != 1 {
				t.Fatalf("seen = %v, want %d files", seen, want)
			}
			name := fmt.Sprintf("during-%v.txt", recursive)
			touch(t, src, name)
			if seen := collect(t, w, 1); seen[name] != 1 {
				t.Fatalf("seen = %v, want %s", seen, name)
			}
			os.Remove(filepath.Join(src, name))
		})
	}
}

func TestOverflowRequestsScan(t *testing.T) {
	w := newWatcher(t, 1, models.Rule{Source: t.TempDir(), Destination: "out"})
	missed := make(chan struct{}, 10)
	w.OnMissed = func() { missed <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)
	<-missed // the watches were set up

	w.fsw.Errors <- fsnotify.ErrEventOverflow
	select {
	case <-missed:
	case <-time.After(5 * time.Second):
		t.Fatal("no scan was requested")
	}
}

func TestNewSubfolders(t *testing.T) {
	src, staging := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(staging, "album", "disc"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(t, staging, "album", "cover.txt")
	touch(t, staging, "album", "disc", "track.txt")

	w := newWatcher(t, 10, models.Rule{Source: src, Destination: "out", Recursive: true})
	start(t, w)
	if err := os.Rename(filepath.Join(staging, "album"), filepath.Join(src, "album")); err != nil {
		t.Fatal(err)
	}
	if seen := collect(t, w, 2); seen["cover.txt"] != 1 || seen["track.txt"] != 1 {
		t.Fatalf("seen = %v", seen)
	}
	touch(t, src, "album", "disc", "later.txt")
	if seen := collect(t, w, 1); seen["later.txt"] != 1 {
		t.Fatalf("seen = %v", seen)
	}
}

func TestStopWhileEventsAreWaiting(t *testing.T) {
	src := t.TempDir()
	w := newWatcher(t, 1, models.Rule{Source: src, Destination: "out"})
	stop := start(t, w)
	for i := range 20 {
		touch(t, src, fmt.Sprintf("%d.txt", i)) // nobody receives these
	}
	time.Sleep(5 * cooldown)
	stop() // used to panic: send on closed channel
	for range w.Events() {
	}
}

// A big folder must not cost a goroutine per file, nor more with every scan.
func TestManyWaitingFilesStayCheap(t *testing.T) {
	src := t.TempDir()
	ruleList := []models.Rule{{Source: src, Destination: "out"}}
	const files = 2000
	paths := make([]string, files)
	for i := range paths {
		paths[i] = filepath.Join(src, fmt.Sprintf("%d.txt", i))
		touch(t, paths[i])
	}
	w := newWatcher(t, 1)
	start(t, w)
	w.rules.Store(&ruleList)

	before := runtime.NumGoroutine()
	for range 20 { // scans, while nobody takes the events
		for _, path := range paths {
			w.Submit(path)
		}
		time.Sleep(2 * cooldown)
	}
	if grown := runtime.NumGoroutine() - before; grown > 50 {
		t.Errorf("%d more goroutines while %d files wait", grown, files)
	}
	for name, n := range collect(t, w, files) {
		if n > 2 { // one may already have left the queue for the pipeline
			t.Errorf("%s was dispatched %d times", name, n)
		}
	}
}

// Adding watches waits for fsnotify, which waits for its events to be taken.
func TestWatchingManyFoldersUnderLoadDoesNotDeadlock(t *testing.T) {
	src := t.TempDir()
	rule := models.Rule{Source: src, Destination: "out", Recursive: true}
	w := newWatcher(t, 1000, rule)
	start(t, w)

	const folders, files = 60, 10
	go func() {
		for range 20 {
			w.UpdateRules([]models.Rule{rule})
			w.UpdateRules([]models.Rule{{Source: src, Destination: "out"}})
		}
		w.UpdateRules([]models.Rule{rule})
	}()
	for i := range folders {
		dir := filepath.Join(src, fmt.Sprint(i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for j := range files {
			touch(t, dir, fmt.Sprintf("%d-%d.txt", i, j))
		}
	}
	touch(t, src, "last.txt")
	deadline := time.After(20 * time.Second)
	for {
		select {
		case event := <-w.Events():
			if event.FileName == "last.txt" {
				return
			}
		case <-deadline:
			t.Fatal("watcher stopped delivering events")
		}
	}
}
