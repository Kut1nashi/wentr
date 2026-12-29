package stdin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse_BOMCRLFQuotesSlashesDedupe(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "alpha.txt")
	f2 := filepath.Join(dir, "sub", "beta.txt")
	if err := os.MkdirAll(filepath.Dir(f2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f1, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	input := "\xEF\xBB\xBF" +
		"\"" + f1 + "\"\r\n" +
		"   \r\n" +
		"'" + filepath.ToSlash(strings.ToUpper(f1)) + "'\n" +
		filepath.ToSlash(f2) + "\r\n" +
		"\n"

	wl, err := Parse(strings.NewReader(input), Options{})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(wl.Files) != 2 {
		t.Fatalf("expected 2 unique files, got %d: %v", len(wl.Files), wl.Files)
	}
	if len(wl.DirGroups) != 2 {
		t.Fatalf("expected 2 dir groups, got %d", len(wl.DirGroups))
	}
}

func TestParse_DeduplicatesParentDirectories(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, p)
	}

	wl, err := Parse(strings.NewReader(strings.Join(lines, "\n")), Options{})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(wl.Files) != 4 {
		t.Fatalf("expected 4 files, got %d", len(wl.Files))
	}
	if len(wl.DirGroups) != 1 {
		t.Fatalf("expected 1 deduplicated dir group, got %d", len(wl.DirGroups))
	}
}

func TestParse_MissingPathErrorAndIgnoreMissing(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "exists.txt")
	missing := filepath.Join(dir, "does_not_exist.txt")
	if err := os.WriteFile(existing, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	input := existing + "\n" + missing + "\n"
	if _, err := Parse(strings.NewReader(input), Options{IgnoreMissing: false}); err == nil {
		t.Fatal("expected error for missing path when IgnoreMissing is false")
	}

	wl, err := Parse(strings.NewReader(input), Options{IgnoreMissing: true})
	if err != nil {
		t.Fatalf("expected success with IgnoreMissing, got: %v", err)
	}
	if len(wl.Files) != 1 || len(wl.Missing) != 1 {
		t.Fatalf("unexpected counts: files=%d missing=%d", len(wl.Files), len(wl.Missing))
	}
}

func TestParse_EmptyInput(t *testing.T) {
	if _, err := Parse(strings.NewReader("\xEF\xBB\xBF\r\n   \n"), Options{}); err == nil {
		t.Fatal("expected error on empty input")
	}
}

func TestParse_RelativePathWithBaseDir(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "main.go")
	if err := os.WriteFile(f, []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := Parse(strings.NewReader("src/main.go\n"), Options{BaseDir: dir})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(wl.Files) != 1 || wl.Files[0] != f {
		t.Fatalf("expected %q, got %v", f, wl.Files)
	}
}

func TestParse_DirectoryEntry(t *testing.T) {
	dir := t.TempDir()
	wl, err := Parse(strings.NewReader(dir+"\n"), Options{})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(wl.Dirs) != 1 {
		t.Fatalf("expected 1 dir, got %d", len(wl.Dirs))
	}
	dg := wl.DirGroups[strings.ToLower(filepath.Clean(dir))]
	if dg == nil || !dg.WatchDirAdd {
		t.Fatal("expected WatchDirAdd=true on directory group")
	}
}
