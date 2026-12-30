package watcher

import (
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Kut1nashi/wentr/internal/stdin"
)

// Kind identifies the category of a filesystem event emitted by a Watcher.
type Kind int

const (
	// EventModified indicates one or more watched files changed (write, rename-over, attribute, recreation).
	EventModified Kind = iota + 1
	// EventDirAdded indicates a new file or directory appeared inside a watched directory (-d mode).
	EventDirAdded
)

func (k Kind) String() string {
	switch k {
	case EventModified:
		return "modified"
	case EventDirAdded:
		return "dir_added"
	default:
		return "unknown"
	}
}

// Event represents a debounced filesystem notification.
type Event struct {
	Kind  Kind
	Paths []string // Ordered unique absolute paths; Paths[0] is used for /_ replacement.
	Time  time.Time
}

// Options configures watcher behavior.
type Options struct {
	Debounce    time.Duration // Window to coalesce bursts of write/rename events (default 80ms).
	Poll        time.Duration // If > 0, use stat polling fallback instead of ReadDirectoryChangesW.
	WatchDirAdd bool          // Emit EventDirAdded when new entries appear in watched directories (-d).
}

// Watcher delivers filtered, debounced filesystem events until Close is called.
type Watcher interface {
	Events() <-chan Event
	Errors() <-chan error
	Mode() string
	DirHandleCount() int
	Close() error
}

// New returns either a polling watcher (when opts.Poll > 0) or the native
// Win32 ReadDirectoryChangesW watcher.
func New(wl *stdin.WatchList, opts Options) (Watcher, error) {
	if opts.Debounce <= 0 {
		opts.Debounce = 80 * time.Millisecond
	}
	if opts.Poll > 0 {
		w, err := newPollWatcher(wl, opts)
		if err != nil {
			return nil, err
		}
		return w, nil
	}
	w, err := newWin32Watcher(wl, opts)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// debouncer coalesces bursts of EventModified notifications into a single
// batch Event while preserving first-seen path order. EventDirAdded bypasses
// normal coalescing after verifying the new path still exists on disk (avoiding
// false positives from short-lived atomic-save temp files).
type debouncer struct {
	window time.Duration
	events chan Event
	stop   chan struct{}

	mu      sync.Mutex
	pending []string
	seen    map[string]struct{}
	timer   *time.Timer
	closed  bool
	wg      sync.WaitGroup
}

func newDebouncer(window time.Duration, events chan Event, stop chan struct{}) *debouncer {
	return &debouncer{
		window: window,
		events: events,
		stop:   stop,
		seen:   make(map[string]struct{}),
	}
}

func (d *debouncer) addModified(path string) {
	key := strings.ToLower(path)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if _, ok := d.seen[key]; !ok {
		d.seen[key] = struct{}{}
		d.pending = append(d.pending, path)
	}
	if d.timer != nil {
		d.timer.Reset(d.window)
		return
	}
	d.timer = time.AfterFunc(d.window, d.flush)
}

func (d *debouncer) flush() {
	d.mu.Lock()
	if d.closed || len(d.pending) == 0 {
		d.timer = nil
		d.mu.Unlock()
		return
	}
	paths := d.pending
	d.pending = nil
	d.seen = make(map[string]struct{})
	d.timer = nil
	d.mu.Unlock()

	ev := Event{
		Kind:  EventModified,
		Paths: paths,
		Time:  time.Now(),
	}
	select {
	case d.events <- ev:
	case <-d.stop:
	}
}

// addDirAdded checks after a short settle delay whether the newly created path
// still exists on disk. This prevents editors' transient atomic-save temp files
// (e.g. foo.go.tmp renamed onto foo.go within milliseconds) from spuriously
// triggering -d exits.
func (d *debouncer) addDirAdded(path string, settle time.Duration) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		if settle > 0 {
			t := time.NewTimer(settle)
			select {
			case <-t.C:
			case <-d.stop:
				t.Stop()
				return
			}
		}
		if _, err := os.Stat(path); err != nil {
			// Disappeared (likely a transient atomic-save temp file).
			return
		}
		ev := Event{
			Kind:  EventDirAdded,
			Paths: []string{path},
			Time:  time.Now(),
		}
		select {
		case d.events <- ev:
		case <-d.stop:
		}
	}()
}

func (d *debouncer) close() {
	d.mu.Lock()
	d.closed = true
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
	d.wg.Wait()
}
