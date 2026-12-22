package rules

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"symlinks/internal/models"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	const ok = `[{"source":"C:\\in","destination":"C:\\out"}]`
	for name, tc := range map[string]struct {
		json    string
		wantErr string
	}{
		"plain":                   {ok, ""},
		"byte-order mark":         {"\xef\xbb\xbf" + ok, ""},
		"empty file":              {"", ""},
		"only a byte-order mark":  {"\xef\xbb\xbf", ""},
		"known policy":            {`[{"source":"C:\\in","destination":"C:\\out","on_conflict":"keep_newest"}]`, ""},
		"misspelled policy":       {`[{"source":"C:\\in","destination":"C:\\out","on_conflict":"Rename"}]`, "on_conflict"},
		"no source":               {`[{"destination":"C:\\out"}]`, "source is empty"},
		"no destination":          {`[{"source":"C:\\in"}]`, "destination is empty"},
		"destination is source":   {`[{"source":"C:\\in","destination":"c:\\IN\\"}]`, "same folder"},
		"compress in place":       {`[{"source":"C:\\in","actions":[{"type":"compress"}]}]`, ""},
		"action sets destination": {`[{"source":"C:\\in","actions":[{"type":"move","destination":"C:\\out"}]}]`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rules.json")
			write(t, path, tc.json)
			_, err := Load(path)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestMatch(t *testing.T) {
	info, err := os.Stat(os.Args[0]) // any real file; its size is > 1 byte
	if err != nil {
		t.Fatal(err)
	}
	down := func(dest string) models.Rule { return models.Rule{Source: `C:\Users\me\Down`, Destination: dest} }
	recursive := func(r models.Rule) models.Rule { r.Recursive = true; return r }

	for name, tc := range map[string]struct {
		path  string
		rules []models.Rule
		want  string // destination of the matching rule, "" for none
	}{
		"file in source":              {`C:\Users\me\Down\a.txt`, []models.Rule{down("out")}, "out"},
		"different case":              {`c:\users\ME\down\a.txt`, []models.Rule{down("out")}, "out"},
		"folder with the same prefix": {`C:\Users\me\Downloads\a.txt`, []models.Rule{recursive(down("out"))}, ""},
		"subfolder, not recursive":    {`C:\Users\me\Down\sub\a.txt`, []models.Rule{down("out")}, ""},
		"subfolder, recursive":        {`C:\Users\me\Down\sub\a.txt`, []models.Rule{recursive(down("out"))}, "out"},
		"drive root":                  {`D:\sub\a.txt`, []models.Rule{{Source: `D:\`, Destination: "out", Recursive: true}}, "out"},
		"already in own destination": {`C:\Users\me\Down\PDFs\a.txt`,
			[]models.Rule{recursive(down(`C:\Users\me\Down\PDFs`))}, ""},
		"already in another rule's destination": {`C:\Users\me\Down\PDFs\a.txt`,
			[]models.Rule{recursive(down("out")), {Source: `C:\x`, Destination: `C:\Users\me\Down\PDFs`}}, ""},
		"rules chained through a folder": {`C:\inbox\a.txt`,
			[]models.Rule{down(`C:\inbox`), {Source: `C:\inbox`, Destination: "archive"}}, "archive"},
		"unfinished copy": {`C:\Users\me\Down\a.txt` + models.TempSuffix, []models.Rule{down("out")}, ""},
		"compressed file for a compress rule": {`C:\Users\me\Down\a.txt.gz`,
			[]models.Rule{{Source: `C:\Users\me\Down`, Actions: []models.ActionConfig{{Type: models.ActionCompress}}}}, ""},
		"first rule's pattern fails, second matches": {`C:\Users\me\Down\a.txt`,
			[]models.Rule{
				{Source: `C:\Users\me\Down`, Destination: "invoices", Match: &models.MatchConfig{Pattern: "invoice_*"}},
				down("rest"),
			}, "rest"},
		"no rule's criteria fit": {`C:\Users\me\Down\a.txt`,
			[]models.Rule{{Source: `C:\Users\me\Down`, Destination: "out", Match: &models.MatchConfig{MaxSizeBytes: 1}}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rule, _, ok := Match(tc.path, info, tc.rules)
			if ok != (tc.want != "") || rule.Destination != tc.want {
				t.Fatalf("matched %v with destination %q, want %q", ok, rule.Destination, tc.want)
			}
		})
	}
}

func TestMatchLeavesSystemFilesAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "desktop.ini")
	write(t, path, "x")
	name, _ := syscall.UTF16PtrFromString(path)
	if err := syscall.SetFileAttributes(name, syscall.FILE_ATTRIBUTE_SYSTEM|syscall.FILE_ATTRIBUTE_HIDDEN); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := Match(path, info, []models.Rule{{Source: dir, Destination: "out"}}); ok {
		t.Fatal("matched a Windows system file")
	}
}

func TestHotReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.json")
	write(t, path, `[]`)

	hr, err := NewHotReloader(path, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	reloaded := make(chan int, 10)
	hr.OnReload = func(newRules, _ []models.Rule) { reloaded <- len(newRules) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hr.Watch(ctx)
	time.Sleep(200 * time.Millisecond) // let the watch start

	one := `{"source":"C:\\in","destination":"C:\\out"}`
	replace := func(content string) {
		write(t, path+".new", content)
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	for i, save := range []func(){
		func() { write(t, path, "["+one+"]") },
		func() { replace("[" + one + "," + one + "]") },
		func() { replace("[" + one + "," + one + "," + one + "]") }, // a second replace must work too
	} {
		save()
		select {
		case n := <-reloaded:
			if n != i+1 {
				t.Fatalf("save %d: reloaded %d rules, want %d", i+1, n, i+1)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("save %d was not noticed", i+1)
		}
	}

	replace(`[{"source":"C:\\in","destination":"C:\\out","on_conflict":"typo"}]`)
	time.Sleep(time.Second)
	if n := len(hr.Rules()); n != 3 {
		t.Fatalf("a bad file replaced the working rules: have %d, want 3", n)
	}
}
