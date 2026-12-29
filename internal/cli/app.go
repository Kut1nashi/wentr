package cli

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Kut1nashi/wentr/internal/runner"
	"github.com/Kut1nashi/wentr/internal/stdin"
	"github.com/Kut1nashi/wentr/internal/watcher"
)

// IO bundles streams for testability and embedding.
type IO struct {
	Stdin  io.Reader
	Stdout *os.File
	Stderr *os.File
}

// Run executes the wentr CLI with the provided arguments and returns an exit code.
func Run(args []string, stdio IO) int {
	if stdio.Stdin == nil {
		stdio.Stdin = os.Stdin
	}
	if stdio.Stdout == nil {
		stdio.Stdout = os.Stdout
	}
	if stdio.Stderr == nil {
		stdio.Stderr = os.Stderr
	}

	opts, err := ParseArgs(args)
	if err != nil {
		fmt.Fprintf(stdio.Stderr, "wentr: %v\n", err)
		return 1
	}
	if opts.ShowHelp {
		fmt.Fprint(stdio.Stdout, UsageText())
		return 0
	}
	if opts.ShowVersion {
		fmt.Fprintf(stdio.Stdout, "wentr %s\n", Version)
		return 0
	}
	if len(opts.Command) == 0 {
		fmt.Fprintln(stdio.Stderr, "wentr: missing utility command (use -h for usage)")
		return 1
	}

	var wl *stdin.WatchList
	if opts.ListFile != "" {
		wl, err = stdin.ParseFile(opts.ListFile, stdin.Options{IgnoreMissing: opts.IgnoreMissing})
	} else {
		wl, err = stdin.Parse(stdio.Stdin, stdin.Options{IgnoreMissing: opts.IgnoreMissing})
	}
	if err != nil {
		fmt.Fprintf(stdio.Stderr, "wentr: %v\n", err)
		return 1
	}

	emitter := newEventEmitter(opts.JSONEvents, stdio.Stderr)

	w, err := watcher.New(wl, watcher.Options{
		Debounce:    opts.Debounce,
		Poll:        opts.Poll,
		WatchDirAdd: opts.DirWatch,
	})
	if err != nil {
		emitter.emit(EventRecord{Type: "error", Message: err.Error()})
		fmt.Fprintf(stdio.Stderr, "wentr: %v\n", err)
		return 1
	}
	defer w.Close()

	emitter.emit(EventRecord{
		Type:       "start",
		Version:    Version,
		Mode:       w.Mode(),
		Files:      len(wl.Files),
		Dirs:       len(wl.Dirs),
		DirHandles: w.DirHandleCount(),
	})

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	stopKeys := make(chan struct{})
	defer close(stopKeys)
	var keyCh <-chan keyAction
	if !opts.NonInteractive {
		keyCh = startKeyReader(stopKeys)
	}

	rcfg := runner.Config{
		Args:      opts.Command,
		ShellMode: opts.ShellMode,
		Shell:     opts.Shell,
		Stdout:    stdio.Stdout,
		Stderr:    stdio.Stderr,
	}

	var active *runner.Process
	var activeDone <-chan runner.ExitResult
	var pendingPaths []string

	mergePending := func(paths []string) {
		seen := make(map[string]struct{}, len(pendingPaths)+len(paths))
		for _, p := range pendingPaths {
			seen[p] = struct{}{}
		}
		for _, p := range paths {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				pendingPaths = append(pendingPaths, p)
			}
		}
	}

	stopActive := func() {
		if active == nil {
			return
		}
		res := active.Stop(opts.Grace)
		emitter.emit(EventRecord{
			Type:       "run_exit",
			ExitCode:   intPtr(res.ExitCode),
			DurationMS: res.Duration.Milliseconds(),
			Killed:     res.Killed,
		})
		active = nil
		activeDone = nil
	}

	startRun := func(trigger string, paths []string) bool {
		if active != nil {
			stopActive()
		}
		clearScreen(stdio.Stdout, opts.ClearScreen)

		changed := ""
		if len(paths) > 0 {
			changed = paths[0]
		} else {
			changed = wl.FirstPath()
		}

		emitter.emit(EventRecord{
			Type:    "change",
			Trigger: trigger,
			Paths:   paths,
		})

		proc, startErr := runner.Start(rcfg, changed)
		if startErr != nil {
			emitter.emit(EventRecord{Type: "error", Message: startErr.Error()})
			fmt.Fprintf(stdio.Stderr, "wentr: %v\n", startErr)
			return false
		}
		active = proc
		activeDone = proc.Done()
		emitter.emit(EventRecord{
			Type:    "run_start",
			Command: proc.Command,
			PID:     proc.PID,
		})
		return true
	}

	// Initial run unless -p (postpone) is specified.
	if !opts.Postpone {
		var initPaths []string
		if fp := wl.FirstPath(); fp != "" {
			initPaths = []string{fp}
		}
		if !startRun("initial", initPaths) && opts.OneShot {
			emitter.emit(EventRecord{Type: "exit", ExitCode: intPtr(1), Reason: "start_error"})
			return 1
		}
	}

	for {
		select {
		case <-sigCh:
			stopActive()
			emitter.emit(EventRecord{Type: "exit", ExitCode: intPtr(0), Reason: "interrupt"})
			return 0

		case action, ok := <-keyCh:
			if !ok {
				keyCh = nil
				continue
			}
			switch action {
			case keyQuit:
				stopActive()
				emitter.emit(EventRecord{Type: "exit", ExitCode: intPtr(0), Reason: "quit"})
				return 0
			case keyRerun:
				if opts.Restart || active == nil {
					startRun("manual", []string{wl.FirstPath()})
				}
			}

		case res, ok := <-activeDone:
			if !ok {
				active = nil
				activeDone = nil
				continue
			}
			active = nil
			activeDone = nil
			emitter.emit(EventRecord{
				Type:       "run_exit",
				ExitCode:   intPtr(res.ExitCode),
				DurationMS: res.Duration.Milliseconds(),
				Killed:     res.Killed,
			})
			if opts.OneShot {
				emitter.emit(EventRecord{Type: "exit", ExitCode: intPtr(res.ExitCode), Reason: "oneshot"})
				return res.ExitCode
			}
			if len(pendingPaths) > 0 {
				queued := pendingPaths
				pendingPaths = nil
				startRun("fs_queued", queued)
			}

		case ev, ok := <-w.Events():
			if !ok {
				stopActive()
				emitter.emit(EventRecord{Type: "exit", ExitCode: intPtr(0), Reason: "watcher_closed"})
				return 0
			}
			switch ev.Kind {
			case watcher.EventDirAdded:
				var added string
				if len(ev.Paths) > 0 {
					added = ev.Paths[0]
				}
				emitter.emit(EventRecord{Type: "dir_added", Path: added})
				stopActive()
				emitter.emit(EventRecord{Type: "exit", ExitCode: intPtr(2), Reason: "dir_added"})
				return 2
			case watcher.EventModified:
				if opts.Restart || active == nil {
					pendingPaths = nil
					startRun("fs", ev.Paths)
				} else {
					// Preserve changes saved while a non-restart command is running
					// so the next run picks up the latest edits instead of dropping them.
					mergePending(ev.Paths)
				}
			}

		case werr, ok := <-w.Errors():
			if !ok {
				continue
			}
			emitter.emit(EventRecord{Type: "error", Message: werr.Error()})
			fmt.Fprintf(stdio.Stderr, "wentr: watcher error: %v\n", werr)
			// Avoid tight error loops if a handle fails unexpectedly.
			time.Sleep(50 * time.Millisecond)
		}
	}
}
