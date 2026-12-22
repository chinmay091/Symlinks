package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"symlinks/internal/models"
	"symlinks/internal/mover"
	"symlinks/internal/notify"
	"symlinks/internal/pipeline"
	"symlinks/internal/store"
)

// This file produces the numbers in BENCHMARKS.md:
//
//	go test ./cmd/symlinks -run TestMeasure -measure -files 1000 -rounds 5 -v -timeout 2h
//	go test ./cmd/symlinks -run TestMeasure -measure -files 10000 -rounds 3 -v -timeout 2h
var (
	measureFlag   = flag.Bool("measure", false, "run the benchmark")
	measureFiles  = flag.Int("files", 1000, "number of files in a batch")
	measureRounds = flag.Int("rounds", 5, "samples of each configuration, after a warm-up round of at most 1000 files")
)

const measureFileSize = 16 << 10

// sample is one batch of files moved by one method.
type sample struct {
	elapsed   time.Duration   // until all work was finished, including the audit log
	latencies []time.Duration // of each file, from being detected to being moved
}

// method moves the named files from src to dst. db is a path for its database.
type method struct {
	name string
	run  func(t *testing.T, names []string, src, dst, db string) sample
}

func TestMeasure(t *testing.T) {
	if !*measureFlag {
		t.Skip("only runs with -measure")
	}
	batch := []method{
		{"naive loop", naiveLoop},
		{"loop with the same safety work", safeLoop},
		{"pipeline", pipelineWith("")},
		{"pipeline, synchronous=NORMAL", pipelineWith("?_pragma=synchronous(NORMAL)")},
	}
	for _, crossDrive := range []bool{false, true} {
		measure(t, "batch", batch, *measureFiles, crossDrive)
		measure(t, "live", []method{{"daemon", liveDaemon}}, *measureFiles, crossDrive)
	}
}

// measure prints one table row for each method. The methods take turns, so
// that a slow moment on the machine doesn't count against only one of them.
func measure(t *testing.T, kind string, methods []method, count int, crossDrive bool) {
	samples := make([][]sample, len(methods))
	for round := range *measureRounds + 1 {
		for i := range methods {
			i := (i + round) % len(methods)
			if round == 0 {
				measureOnce(t, methods[i], min(count, 1000), crossDrive) // warm-up
				continue
			}
			samples[i] = append(samples[i], measureOnce(t, methods[i], count, crossDrive))
		}
	}

	drive := "same drive"
	if crossDrive {
		drive = "across drives"
	}
	for i, m := range methods {
		var rates []float64
		var latencies []time.Duration
		for _, s := range samples[i] {
			rates = append(rates, float64(count)/s.elapsed.Seconds())
			latencies = append(latencies, s.latencies...)
		}
		slices.Sort(rates)
		slices.Sort(latencies)
		percentile := func(p int) string {
			return fmt.Sprintf("%.3f s", latencies[(len(latencies)*p+99)/100-1].Seconds())
		}
		fmt.Printf("| %s | %s | %d | %s | %.0f (%.0f–%.0f) | %s | %s | %s |\n", kind, drive, count, m.name,
			rates[len(rates)/2], rates[0], rates[len(rates)-1], percentile(50), percentile(95), percentile(99))
	}
}

func measureOnce(t *testing.T, m method, count int, crossDrive bool) sample {
	t.Helper()
	base := t.TempDir()
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
	if crossDrive { // next to this package, which must be on another drive than the temp folder
		other, err := os.MkdirTemp(".", "measure-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(other)
		if dst, err = filepath.Abs(filepath.Join(other, "dst")); err != nil {
			t.Fatal(err)
		}
		if strings.EqualFold(filepath.VolumeName(src), filepath.VolumeName(dst)) {
			t.Fatal("the temp folder and the repository are on the same drive")
		}
	}
	for _, dir := range []string{src, dst} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("%05d.bin", i)
	}
	if m.name != "daemon" { // which has to see the files arrive
		writeFiles(t, src, names)
		time.Sleep(time.Second)
	}

	s := m.run(t, names, src, dst, filepath.Join(base, "measure.db"))

	left, _ := os.ReadDir(src)
	arrived, _ := os.ReadDir(dst)
	if len(left) != 0 || len(arrived) != count || len(s.latencies) != count {
		t.Fatalf("%s: %d files arrived, %d left, %d timed, want %d", m.name, len(arrived), len(left), len(s.latencies), count)
	}
	os.RemoveAll(src)
	os.RemoveAll(dst)
	return s
}

// writeFiles creates files with random content, the same on every run, and
// returns when each was finished.
func writeFiles(t *testing.T, dir string, names []string) map[string]time.Time {
	t.Helper()
	random := rand.New(rand.NewSource(1))
	content := make([]byte, measureFileSize)
	finished := make(map[string]time.Time, len(names))
	for _, name := range names {
		random.Read(content)
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
		finished[name] = time.Now()
	}
	return finished
}

// naiveLoop is the few lines one would write without this project.
func naiveLoop(t *testing.T, names []string, src, dst, _ string) sample {
	s := sample{}
	start := time.Now()
	for _, name := range names {
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		if os.Rename(from, to) != nil {
			if err := copyAndDelete(from, to); err != nil {
				t.Fatal(err)
			}
		}
		s.latencies = append(s.latencies, time.Since(start))
	}
	s.elapsed = time.Since(start)
	return s
}

func copyAndDelete(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	in.Close()
	return os.Remove(from)
}

func openStore(t *testing.T, path string) (*store.EventStore, *store.Ledger) {
	t.Helper()
	s, err := store.Open(path, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return s, store.NewLedger(s)
}

// safeLoop does what the pipeline does for each file, in a single goroutine.
func safeLoop(t *testing.T, names []string, src, dst, db string) sample {
	audit, ledger := openStore(t, db)
	defer audit.Close()
	rule := models.Rule{Source: src, Destination: dst}

	s := sample{}
	start := time.Now()
	for _, name := range names {
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		info, err := os.Stat(from)
		if err != nil || ledger.Handled(from, rule, info) {
			t.Fatalf("%s: handled already, or %v", name, err)
		}
		if mover.Busy(from, true) {
			t.Fatalf("%s is busy", from)
		}
		if _, err := os.Stat(to); err == nil {
			t.Fatalf("%s exists", to)
		}
		result, err := mover.Move(from, to, ledger)
		if err != nil {
			t.Fatal(err)
		}
		s.latencies = append(s.latencies, time.Since(start))
		err = audit.Record(models.Result{
			Event:   models.FileEvent{SourcePath: from, DestPath: to, FileName: name, Rule: rule, Timestamp: time.Now()},
			Success: true, Method: result.Method, SourceHash: result.SourceHash, BytesMoved: result.BytesCopied, Action: models.ActionMove,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	s.elapsed = time.Since(start)
	return s
}

// pipelineWith runs the daemon's pipeline and audit log. options are added to
// the database path.
func pipelineWith(options string) func(t *testing.T, names []string, src, dst, db string) sample {
	return func(t *testing.T, names []string, src, dst, db string) sample {
		audit, ledger := openStore(t, db+options)
		defer audit.Close()
		rule := models.Rule{Source: src, Destination: dst}
		moved := &moveTimes{at: make(map[string]time.Time)}
		in := make(chan models.FileEvent, eventBufferSize)
		p := pipeline.New(in, false, ledger, log.New(moved, "", 0))
		p.OnResult(func(r models.Result) {
			if err := audit.Record(r); err != nil {
				t.Error(err)
			}
		})

		start := time.Now()
		p.Start(context.Background())
		for _, name := range names {
			in <- models.FileEvent{
				SourcePath: filepath.Join(src, name), DestPath: filepath.Join(dst, name),
				FileName: name, Rule: rule, Timestamp: time.Now(),
			}
		}
		close(in)
		p.Drain(context.Background())

		s := sample{elapsed: time.Since(start)}
		for _, at := range moved.at {
			s.latencies = append(s.latencies, at.Sub(start))
		}
		return s
	}
}

// liveDaemon runs the whole daemon with its real settings, except for desktop
// notifications, and writes files into its source folder.
func liveDaemon(t *testing.T, names []string, src, dst, db string) sample {
	base := filepath.Dir(db)
	writeRules(t, base, models.Rule{Source: src, Destination: dst})
	moved := &moveTimes{at: make(map[string]time.Time)}
	logger := log.New(moved, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runDaemon(ctx, daemonConfig{
			baseDir: base, cooldown: debounceCooldown, scanInterval: scanInterval,
			apiAddr: "localhost:0", notifier: notify.New(notify.NotifyConfig{}, logger),
		}, logger)
	}()
	time.Sleep(time.Second) // for the watch to be set up

	start := time.Now()
	finished := writeFiles(t, src, names)
	for count, progress := 0, time.Now(); count < len(names); time.Sleep(5 * time.Millisecond) {
		if n := moved.count(); n > count {
			count, progress = n, time.Now()
		} else if time.Since(progress) > time.Minute {
			t.Fatalf("stuck after %d files", count)
		}
	}
	cancel()
	<-stopped

	s := sample{}
	for name, at := range moved.at {
		s.latencies = append(s.latencies, at.Sub(finished[name]))
		s.elapsed = max(s.elapsed, at.Sub(start))
	}
	return s
}

// moveTimes is a log output that notes when each file was moved. The executor
// logs that right after the move.
type moveTimes struct {
	mu sync.Mutex
	at map[string]time.Time
}

func (m *moveTimes) Write(line []byte) (int, error) {
	now := time.Now()
	if _, rest, ok := bytes.Cut(line, []byte("MOVED: '")); ok {
		name, _, _ := bytes.Cut(rest, []byte("'"))
		m.mu.Lock()
		m.at[string(name)] = now
		m.mu.Unlock()
	}
	return len(line), nil
}

func (m *moveTimes) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.at)
}
