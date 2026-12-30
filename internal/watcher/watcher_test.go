package watcher

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Kut1nashi/wentr/internal/stdin"
)

func waitForEvent(t *testing.T, w Watcher, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev := <-w.Events():
		return ev
	case err := <-w.Errors():
		t.Fatalf("unexpected watcher error: %v", err)
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for event after %s", timeout)
	}
	return Event{}
}

func assertNoEvent(t *testing.T, w Watcher, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-w.Events():
		t.Fatalf("unexpected event: %v %v", ev.Kind, ev.Paths)
	case err := <-w.Errors():
		t.Fatalf("unexpected watcher error: %v", err)
	case <-time.After(wait):
	}
}

func TestWin32Watcher_SingleFileAndIgnoreUnwatched(t *testing.T) {
	dir := t.TempDir()
	watched := filepath.Join(dir, "watched.txt")
	unwatched := filepath.Join(dir, "ignored.txt")
	if err := os.WriteFile(watched, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unwatched, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := stdin.Parse(strings.NewReader(watched+"\n"+watched+"\n"), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(wl, Options{Debounce: 60 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if w.Mode() != "win32" {
		t.Fatalf("expected win32 mode, got %s", w.Mode())
	}
	if w.DirHandleCount() != 1 {
		t.Fatalf("expected 1 dir handle, got %d", w.DirHandleCount())
	}

	// Give ReadDirectoryChangesW goroutine a moment to register.
	time.Sleep(50 * time.Millisecond)

	// Modifying an unwatched file in the same directory must NOT trigger.
	if err := os.WriteFile(unwatched, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertNoEvent(t, w, 220*time.Millisecond)

	// Modifying the watched file MUST trigger.
	if err := os.WriteFile(watched, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	ev := waitForEvent(t, w, 2*time.Second)
	if ev.Kind != EventModified {
		t.Fatalf("expected EventModified, got %v", ev.Kind)
	}
	if len(ev.Paths) != 1 || !strings.EqualFold(ev.Paths[0], watched) {
		t.Fatalf("unexpected paths: %v", ev.Paths)
	}
}

func TestWin32Watcher_AtomicRenameSave(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.json")
	tmp := filepath.Join(dir, "config.json.tmp")
	if err := os.WriteFile(target, []byte(`{"v":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := stdin.Parse(strings.NewReader(target+"\n"), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(wl, Options{Debounce: 60 * time.Millisecond, WatchDirAdd: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	time.Sleep(50 * time.Millisecond)

	// Simulate VS Code / Vim atomic save: write temp file then rename over target.
	if err := os.WriteFile(tmp, []byte(`{"v":2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, target); err != nil {
		t.Fatal(err)
	}

	ev := waitForEvent(t, w, 2*time.Second)
	if ev.Kind != EventModified {
		t.Fatalf("expected EventModified on atomic rename (not spurious EventDirAdded), got %v (%v)", ev.Kind, ev.Paths)
	}
	if len(ev.Paths) != 1 || !strings.EqualFold(ev.Paths[0], target) {
		t.Fatalf("expected target %q, got %v", target, ev.Paths)
	}
	// Ensure no spurious EventDirAdded follows for the vanished temp file.
	assertNoEvent(t, w, 200*time.Millisecond)
}

func TestWin32Watcher_DebounceCoalescesBurst(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "burst.txt")
	if err := os.WriteFile(f, []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := stdin.Parse(strings.NewReader(f+"\n"), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(wl, Options{Debounce: 120 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	time.Sleep(50 * time.Millisecond)

	for i := 0; i < 5; i++ {
		if err := os.WriteFile(f, []byte(strings.Repeat("x", i+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	ev := waitForEvent(t, w, 2*time.Second)
	if ev.Kind != EventModified {
		t.Fatalf("expected EventModified, got %v", ev.Kind)
	}
	assertNoEvent(t, w, 250*time.Millisecond)
}

func TestWin32Watcher_DirAddEvent(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(existing, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := stdin.Parse(strings.NewReader(existing+"\n"), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(wl, Options{Debounce: 60 * time.Millisecond, WatchDirAdd: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	time.Sleep(50 * time.Millisecond)

	added := filepath.Join(dir, "brand_new.txt")
	if err := os.WriteFile(added, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	ev := waitForEvent(t, w, 2*time.Second)
	if ev.Kind != EventDirAdded {
		t.Fatalf("expected EventDirAdded, got %v (%v)", ev.Kind, ev.Paths)
	}
	if len(ev.Paths) != 1 || !strings.EqualFold(ev.Paths[0], added) {
		t.Fatalf("expected added path %q, got %v", added, ev.Paths)
	}
}

func TestWin32Watcher_DeduplicatesDirHandlesForManyFiles(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for i := 0; i < 50; i++ {
		p := filepath.Join(dir, "f_"+string(rune('a'+(i%26)))+"_"+time.Now().Format("150405")+string(rune('0'+(i/26)))+".txt")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, p)
	}

	wl, err := stdin.Parse(strings.NewReader(strings.Join(lines, "\n")), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(wl, Options{Debounce: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if w.DirHandleCount() != 1 {
		t.Fatalf("expected 1 deduplicated dir handle for 50 files, got %d", w.DirHandleCount())
	}
}

func TestPollWatcher_ModifyAndDirAdd(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "poll.txt")
	if err := os.WriteFile(f, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := stdin.Parse(strings.NewReader(f+"\n"), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(wl, Options{Debounce: 30 * time.Millisecond, Poll: 40 * time.Millisecond, WatchDirAdd: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if w.Mode() != "poll" {
		t.Fatalf("expected poll mode, got %s", w.Mode())
	}

	time.Sleep(80 * time.Millisecond)
	if err := os.WriteFile(f, []byte("v222"), 0o644); err != nil {
		t.Fatal(err)
	}
	ev := waitForEvent(t, w, 2*time.Second)
	if ev.Kind != EventModified {
		t.Fatalf("expected EventModified, got %v", ev.Kind)
	}

	added := filepath.Join(dir, "added_poll.txt")
	if err := os.WriteFile(added, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	ev2 := waitForEvent(t, w, 2*time.Second)
	if ev2.Kind != EventDirAdded {
		t.Fatalf("expected EventDirAdded, got %v", ev2.Kind)
	}
}

func TestWin32Watcher_InitialSubscribeFailurePropagatesAndCleansUp(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	fileA := filepath.Join(dirA, "a.txt")
	fileB := filepath.Join(dirB, "b.txt")
	if err := os.WriteFile(fileA, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	wl, err := stdin.Parse(strings.NewReader(fileA+"\n"+fileB+"\n"), stdin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(wl.DirGroups) != 2 {
		t.Fatalf("expected 2 dir groups, got %d", len(wl.DirGroups))
	}

	origFn := readDirectoryChangesFn
	t.Cleanup(func() { readDirectoryChangesFn = origFn })

	const injectedErr = syscall.Errno(5) // ERROR_ACCESS_DENIED
	var callCount atomic.Int32
	readDirectoryChangesFn = func(
		h syscall.Handle,
		buf *byte,
		bufLen uint32,
		watchSubtree uint32,
		notifyFilter uint32,
		bytesReturned *uint32,
		ov *syscall.Overlapped,
	) (uintptr, error) {
		if callCount.Add(1) == 2 {
			// Simulate the second directory failing its initial ReadDirectoryChangesW call.
			return 0, injectedErr
		}
		return origFn(h, buf, bufLen, watchSubtree, notifyFilter, bytesReturned, ov)
	}

	w, err := New(wl, Options{Debounce: 50 * time.Millisecond})
	if err == nil {
		_ = w.Close()
		t.Fatal("expected error when initial ReadDirectoryChangesW fails on one directory, got nil")
	}
	if w != nil {
		t.Fatalf("expected nil watcher on initial subscribe failure, got %v", w)
	}
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected wrapped errno %v, got %v", injectedErr, err)
	}
	if !strings.Contains(err.Error(), "ReadDirectoryChangesW(") {
		t.Fatalf("expected ReadDirectoryChangesW context in error, got %v", err)
	}

	// Restore real Win32 call and confirm both directories remain watchable cleanly.
	readDirectoryChangesFn = origFn
	w2, err := New(wl, Options{Debounce: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("expected subsequent watcher creation to succeed after teardown: %v", err)
	}
	defer w2.Close()
	if w2.DirHandleCount() != 2 {
		t.Fatalf("expected 2 dir handles, got %d", w2.DirHandleCount())
	}
}
