package mover

import (
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"symlinks/internal/models"
	"symlinks/internal/store"
)

var quiet = log.New(io.Discard, "", 0)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "(none)"
	}
	return string(data)
}

// crossDrive returns a source folder in the temp directory and a destination
// next to this package. Where those are on the same drive, renames between
// them are made to fail the way Windows fails them across drives.
func crossDrive(t *testing.T) (src, dst string) {
	t.Helper()
	src = t.TempDir()
	dst, err := os.MkdirTemp(".", "crossdrive-")
	if err != nil {
		t.Fatal(err)
	}
	dst, _ = filepath.Abs(dst)
	t.Cleanup(func() { os.RemoveAll(dst) })

	if strings.EqualFold(filepath.VolumeName(src), filepath.VolumeName(dst)) {
		t.Log("only one drive available: simulating the second")
		simulateCrossDrive()
		t.Cleanup(func() { rename = os.Rename })
	}
	return src, dst
}

func simulateCrossDrive() {
	rename = func(from, to string) error {
		if !strings.HasSuffix(from, models.TempSuffix) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: windows.ERROR_NOT_SAME_DEVICE}
		}
		return os.Rename(from, to)
	}
}

func openLedger(t *testing.T, path string) *store.Ledger {
	t.Helper()
	s, err := store.Open(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return store.NewLedger(s)
}

func TestMoveAcrossDrives(t *testing.T) {
	srcDir, dstDir := crossDrive(t)
	src, dst := filepath.Join(srcDir, "a.txt"), filepath.Join(dstDir, "new", "a.txt")
	write(t, src, "content")
	modified := time.Now().Add(-240 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(src, modified, modified); err != nil {
		t.Fatal(err)
	}

	ledger := openLedger(t, filepath.Join(srcDir, "test.db"))
	result, err := Move(src, dst, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if result.Method != "copy_verify" || result.SourceHash == "" || result.SourceHash != result.DestHash {
		t.Errorf("result = %+v", result)
	}
	if read(dst) != "content" || read(src) != "(none)" {
		t.Errorf("destination = %q, source = %q", read(dst), read(src))
	}
	if info, err := os.Stat(dst); err != nil || !info.ModTime().Equal(modified) {
		t.Errorf("modification time was not kept: %v, want %v", info.ModTime(), modified)
	}
	if n := len(ledger.Pending()); n != 0 {
		t.Errorf("%d journal entries left", n)
	}
}

func TestFailedVerificationKeepsBothFiles(t *testing.T) {
	srcDir, dstDir := crossDrive(t)
	src, dst := filepath.Join(srcDir, "a.txt"), filepath.Join(dstDir, "a.txt")
	write(t, src, "INCOMING")
	write(t, dst, "PREVIOUS")

	// Damage the copy before it is verified, like a bad disk would
	reached = func(stage string) {
		if stage == "copied" {
			write(t, dst+models.TempSuffix, "DAMAGED!")
		}
	}
	defer func() { reached = func(string) {} }()

	_, err := Move(src, dst, store.NewLedger(nil))
	if err == nil || !strings.Contains(err.Error(), "integrity check failed") {
		t.Fatalf("err = %v, want an integrity failure", err)
	}
	if read(src) != "INCOMING" || read(dst) != "PREVIOUS" || read(dst+models.TempSuffix) != "(none)" {
		t.Fatalf("source = %q, destination = %q, temp = %q", read(src), read(dst), read(dst+models.TempSuffix))
	}
}

// TestCrash kills a real process at each step of a cross-drive move, checks
// that both files survived, and then restarts.
func TestCrash(t *testing.T) {
	if stage := os.Getenv("CRASH_AT"); stage != "" { // this is the child process
		if os.Getenv("SIMULATE") != "" {
			simulateCrossDrive()
		}
		reached = func(s string) {
			if s == stage {
				self, _ := os.FindProcess(os.Getpid())
				self.Kill()
				select {}
			}
		}
		_, err := Move(os.Getenv("SRC"), os.Getenv("DST"), openLedger(t, os.Getenv("DB")))
		t.Fatalf("was not killed: %v", err)
	}

	for stage, wantDst := range map[string]string{
		"copied":   "PREVIOUS",
		"verified": "PREVIOUS",
		"renamed":  "INCOMING",
	} {
		t.Run(stage, func(t *testing.T) {
			srcDir, dstDir := crossDrive(t)
			src, dst := filepath.Join(srcDir, "a.txt"), filepath.Join(dstDir, "a.txt")
			db := filepath.Join(srcDir, "test.db")
			write(t, src, "INCOMING")
			write(t, dst, "PREVIOUS")

			child := exec.Command(os.Args[0], "-test.run=^TestCrash$")
			child.Env = append(os.Environ(), "CRASH_AT="+stage, "SRC="+src, "DST="+dst, "DB="+db)
			if strings.EqualFold(filepath.VolumeName(src), filepath.VolumeName(dst)) {
				child.Env = append(child.Env, "SIMULATE=1")
			}
			if out, err := child.CombinedOutput(); err == nil || strings.Contains(string(out), "was not killed") {
				t.Fatalf("child was not killed: %v\n%s", err, out)
			}

			if read(src) != "INCOMING" || read(dst) != wantDst {
				t.Fatalf("after crash: source = %q, destination = %q, want %q", read(src), read(dst), wantDst)
			}

			// Restart: recover, then the first scan offers what is still there
			ledger := openLedger(t, db)
			if n := len(ledger.Pending()); n != 1 {
				t.Fatalf("%d journal entries after crash, want 1", n)
			}
			Recover(ledger, quiet)
			if read(dst+models.TempSuffix) != "(none)" {
				t.Error("temp file left behind")
			}
			if finished := read(src) == "(none)"; finished != (stage == "renamed") {
				t.Errorf("recovery removed the source: %v", finished)
			}
			if read(src) != "(none)" {
				if _, err := Move(src, dst, ledger); err != nil {
					t.Fatal(err)
				}
			}
			if read(src) != "(none)" || read(dst) != "INCOMING" || len(ledger.Pending()) != 0 {
				t.Fatalf("after restart: source = %q, destination = %q, pending = %v", read(src), read(dst), ledger.Pending())
			}
		})
	}
}

func TestRecoverNeverDeletesTheOnlyCopy(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	ledger := openLedger(t, path("test.db"))

	write(t, path("changed"), "new version")
	write(t, path("changed.out"), "old version")
	ledger.Begin(models.PendingOp{Source: path("changed"), Dest: path("changed.out"), Temp: path("t1"), Move: true})
	write(t, path("missing"), "x")
	ledger.Begin(models.PendingOp{Source: path("missing"), Dest: path("missing.out"), Temp: path("t2"), Move: true})
	write(t, path("copied"), "x")
	write(t, path("copied.out"), "x")
	ledger.Begin(models.PendingOp{Source: path("copied"), Dest: path("copied.out"), Temp: path("t3"), Move: false})
	write(t, path("t4"), "x") // the source is gone and the rename was lost
	ledger.Begin(models.PendingOp{Source: path("gone"), Dest: path("gone.out"), Temp: path("t4"), Move: true})

	Recover(ledger, quiet)
	if read(path("t4")) != "x" {
		t.Error("the only copy was deleted")
	}
	for _, name := range []string{"changed", "missing", "copied"} {
		if read(path(name)) == "(none)" {
			t.Errorf("source %q was deleted", name)
		}
	}
	if n := len(ledger.Pending()); n != 0 {
		t.Errorf("%d journal entries left", n)
	}
}

func TestBusy(t *testing.T) {
	for _, drive := range []string{"same drive", "across drives"} {
		t.Run(drive, func(t *testing.T) {
			srcDir, dstDir := crossDrive(t)
			if drive == "same drive" {
				dstDir = t.TempDir()
				rename = os.Rename
			}
			src, dst := filepath.Join(srcDir, "a.txt"), filepath.Join(dstDir, "a.txt")
			ledger := store.NewLedger(nil)

			// Another program is still writing the source
			f, err := os.Create(src)
			if err != nil {
				t.Fatal(err)
			}
			f.WriteString("half")
			if _, err := Move(src, dst, ledger); !errors.Is(err, ErrBusy) {
				t.Errorf("source open: err = %v, want ErrBusy", err)
			}
			if _, err := Copy(src, dst, ledger); !errors.Is(err, ErrBusy) {
				t.Errorf("source open: copy err = %v, want ErrBusy", err)
			}
			if entries, _ := os.ReadDir(dstDir); len(entries) != 0 {
				t.Errorf("partial file reached the destination: %v", entries)
			}
			f.Close()

			// Another program has the file to be replaced open
			write(t, dst, "PREVIOUS")
			f, err = os.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Move(src, dst, ledger); !errors.Is(err, ErrBusy) {
				t.Errorf("destination open: err = %v, want ErrBusy", err)
			}
			f.Close()
			if read(src) != "half" || read(dst) != "PREVIOUS" {
				t.Errorf("source = %q, destination = %q", read(src), read(dst))
			}

			if _, err := Move(src, dst, ledger); err != nil || read(dst) != "half" {
				t.Errorf("after closing: err = %v, destination = %q", err, read(dst))
			}
		})
	}
}
