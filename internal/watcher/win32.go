//go:build windows

package watcher

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/Kut1nashi/wentr/internal/stdin"
)

const (
	winFileListDirectory = 0x0001

	winFileShareRead   = 0x00000001
	winFileShareWrite  = 0x00000002
	winFileShareDelete = 0x00000004

	winOpenExisting = 3

	winFileFlagBackupSemantics = 0x02000000
	winFileFlagOverlapped      = 0x40000000

	winNotifyChangeFileName   = 0x00000001
	winNotifyChangeDirName    = 0x00000002
	winNotifyChangeAttributes = 0x00000004
	winNotifyChangeSize       = 0x00000008
	winNotifyChangeLastWrite  = 0x00000010

	winActionAdded          = 1
	winActionRemoved        = 2
	winActionModified       = 3
	winActionRenamedOldName = 4
	winActionRenamedNewName = 5

	winErrorIOPending        = syscall.Errno(997)
	winErrorOperationAborted = syscall.Errno(995)
	winErrorNotifyEnumDir    = syscall.Errno(1022)

	winWaitObject0 = 0x00000000
	winWaitObject1 = 0x00000001
	winWaitFailed  = 0xFFFFFFFF
	winInfinite    = 0xFFFFFFFF

	notifyBufferSize = 64 * 1024
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procReadDirectoryChanges = kernel32.NewProc("ReadDirectoryChangesW")
	procGetOverlappedResult  = kernel32.NewProc("GetOverlappedResult")
	procCreateEventW         = kernel32.NewProc("CreateEventW")
	procSetEvent             = kernel32.NewProc("SetEvent")
	procResetEvent           = kernel32.NewProc("ResetEvent")
	procWaitForMultipleObjs  = kernel32.NewProc("WaitForMultipleObjects")
	procCancelIoEx           = kernel32.NewProc("CancelIoEx")
)

// readDirectoryChangesFn allows unit tests to simulate initial or runtime
// ReadDirectoryChangesW failures deterministically.
var readDirectoryChangesFn = func(
	h syscall.Handle,
	buf *byte,
	bufLen uint32,
	watchSubtree uint32,
	notifyFilter uint32,
	bytesReturned *uint32,
	ov *syscall.Overlapped,
) (uintptr, error) {
	r1, _, callErr := procReadDirectoryChanges.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(buf)),
		uintptr(bufLen),
		uintptr(watchSubtree),
		uintptr(notifyFilter),
		uintptr(unsafe.Pointer(bytesReturned)),
		uintptr(unsafe.Pointer(ov)),
		0,
	)
	return r1, callErr
}

type dirWatch struct {
	group    *stdin.DirGroup
	handle   syscall.Handle
	ioEvent  syscall.Handle
	buf      []byte
	ov       syscall.Overlapped
	snapshot map[string]fileStamp // Used for overflow recovery.
}

type fileStamp struct {
	size    int64
	modTime int64
}

type win32Watcher struct {
	opts      Options
	events    chan Event
	errors    chan error
	stopCh    chan struct{}
	stopEvent syscall.Handle
	dirs      []*dirWatch
	debouncer *debouncer

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newWin32Watcher(wl *stdin.WatchList, opts Options) (*win32Watcher, error) {
	stopEv, err := createEvent(true, false)
	if err != nil {
		return nil, fmt.Errorf("create stop event: %w", err)
	}

	w := &win32Watcher{
		opts:      opts,
		events:    make(chan Event, 64),
		errors:    make(chan error, 16),
		stopCh:    make(chan struct{}),
		stopEvent: stopEv,
	}
	w.debouncer = newDebouncer(opts.Debounce, w.events, w.stopCh)

	// Open exactly one overlapped directory handle per unique parent directory.
	for _, dg := range wl.DirGroups {
		h, err := openDirOverlapped(dg.Dir)
		if err != nil {
			_ = w.Close()
			return nil, fmt.Errorf("open directory %q: %w", dg.Dir, err)
		}
		ioEv, err := createEvent(true, false)
		if err != nil {
			_ = syscall.CloseHandle(h)
			_ = w.Close()
			return nil, fmt.Errorf("create io event for %q: %w", dg.Dir, err)
		}

		snap := make(map[string]fileStamp, len(dg.Files))
		for baseKey, full := range dg.Files {
			if info, statErr := os.Stat(full); statErr == nil {
				snap[baseKey] = fileStamp{size: info.Size(), modTime: info.ModTime().UnixNano()}
			}
		}

		dw := &dirWatch{
			group:    dg,
			handle:   h,
			ioEvent:  ioEv,
			buf:      make([]byte, notifyBufferSize),
			snapshot: snap,
		}
		w.dirs = append(w.dirs, dw)
	}

	readyChs := make([]chan error, len(w.dirs))
	for i, dw := range w.dirs {
		ready := make(chan error, 1)
		readyChs[i] = ready
		w.wg.Add(1)
		go w.watchLoop(dw, ready)
	}
	var firstErr error
	for _, ready := range readyChs {
		if err := <-ready; err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		_ = w.Close()
		return nil, firstErr
	}
	return w, nil
}

func (w *win32Watcher) Events() <-chan Event { return w.events }
func (w *win32Watcher) Errors() <-chan error { return w.errors }
func (w *win32Watcher) Mode() string         { return "win32" }
func (w *win32Watcher) DirHandleCount() int  { return len(w.dirs) }

func (w *win32Watcher) Close() error {
	w.closeOnce.Do(func() {
		close(w.stopCh)
		if w.stopEvent != 0 {
			_, _, _ = procSetEvent.Call(uintptr(w.stopEvent))
		}
		for _, dw := range w.dirs {
			if dw.handle != 0 {
				_, _, _ = procCancelIoEx.Call(uintptr(dw.handle), 0)
			}
		}
		w.wg.Wait()
		if w.debouncer != nil {
			w.debouncer.close()
		}
		for _, dw := range w.dirs {
			if dw.handle != 0 {
				_ = syscall.CloseHandle(dw.handle)
				dw.handle = 0
			}
			if dw.ioEvent != 0 {
				_ = syscall.CloseHandle(dw.ioEvent)
				dw.ioEvent = 0
			}
		}
		if w.stopEvent != 0 {
			_ = syscall.CloseHandle(w.stopEvent)
			w.stopEvent = 0
		}
		close(w.events)
		close(w.errors)
	})
	return nil
}

func (w *win32Watcher) watchLoop(dw *dirWatch, ready chan error) {
	defer w.wg.Done()
	var readyOnce sync.Once
	signalReady := func(err error) {
		readyOnce.Do(func() {
			ready <- err
			close(ready)
		})
	}
	defer signalReady(fmt.Errorf("watcher stopped before subscribing %q", dw.group.Dir))

	const notifyFilter = winNotifyChangeFileName |
		winNotifyChangeDirName |
		winNotifyChangeAttributes |
		winNotifyChangeSize |
		winNotifyChangeLastWrite

	handles := [2]syscall.Handle{dw.ioEvent, w.stopEvent}
	firstSub := true

	for {
		select {
		case <-w.stopCh:
			return
		default:
		}

		_, _, _ = procResetEvent.Call(uintptr(dw.ioEvent))
		dw.ov = syscall.Overlapped{HEvent: dw.ioEvent}

		var bytesReturned uint32
		r1, callErr := readDirectoryChangesFn(
			dw.handle,
			&dw.buf[0],
			uint32(len(dw.buf)),
			0, // bWatchSubtree = FALSE (exact parent directory only)
			notifyFilter,
			&bytesReturned,
			&dw.ov,
		)
		if r1 == 0 && callErr != winErrorIOPending {
			subErr := fmt.Errorf("ReadDirectoryChangesW(%s): %w", dw.group.Dir, callErr)
			if firstSub {
				signalReady(subErr)
				return
			}
			if callErr == winErrorOperationAborted {
				return
			}
			w.emitError(subErr)
			return
		}
		if firstSub {
			firstSub = false
			signalReady(nil)
		}

		waitRes, _, waitErr := procWaitForMultipleObjs.Call(
			2,
			uintptr(unsafe.Pointer(&handles[0])),
			0, // bWaitAll = FALSE
			winInfinite,
		)
		switch waitRes {
		case winWaitObject1:
			// Stop signaled: cancel pending overlapped I/O and block until the kernel
			// completes cancellation so dw.ov and dw.buf are never referenced after return.
			_, _, _ = procCancelIoEx.Call(uintptr(dw.handle), uintptr(unsafe.Pointer(&dw.ov)))
			var n uint32
			_, _, _ = procGetOverlappedResult.Call(
				uintptr(dw.handle),
				uintptr(unsafe.Pointer(&dw.ov)),
				uintptr(unsafe.Pointer(&n)),
				1, // bWait = TRUE
			)
			runtime.KeepAlive(dw)
			return
		case winWaitObject0:
			var n uint32
			ok, _, resErr := procGetOverlappedResult.Call(
				uintptr(dw.handle),
				uintptr(unsafe.Pointer(&dw.ov)),
				uintptr(unsafe.Pointer(&n)),
				0,
			)
			runtime.KeepAlive(dw)
			if ok == 0 {
				if resErr == winErrorOperationAborted {
					return
				}
				if resErr == winErrorNotifyEnumDir {
					w.rescanOverflow(dw)
					continue
				}
				w.emitError(fmt.Errorf("GetOverlappedResult(%s): %w", dw.group.Dir, resErr))
				continue
			}
			if n == 0 {
				// Kernel signals buffer overflow with 0 bytes returned.
				w.rescanOverflow(dw)
				continue
			}
			w.processBuffer(dw, dw.buf[:n])
		case winWaitFailed:
			_, _, _ = procCancelIoEx.Call(uintptr(dw.handle), uintptr(unsafe.Pointer(&dw.ov)))
			var n uint32
			_, _, _ = procGetOverlappedResult.Call(
				uintptr(dw.handle),
				uintptr(unsafe.Pointer(&dw.ov)),
				uintptr(unsafe.Pointer(&n)),
				1,
			)
			runtime.KeepAlive(dw)
			w.emitError(fmt.Errorf("WaitForMultipleObjects(%s): %w", dw.group.Dir, waitErr))
			return
		default:
			_, _, _ = procCancelIoEx.Call(uintptr(dw.handle), uintptr(unsafe.Pointer(&dw.ov)))
			var n uint32
			_, _, _ = procGetOverlappedResult.Call(
				uintptr(dw.handle),
				uintptr(unsafe.Pointer(&dw.ov)),
				uintptr(unsafe.Pointer(&n)),
				1,
			)
			runtime.KeepAlive(dw)
			return
		}
	}
}

func (w *win32Watcher) processBuffer(dw *dirWatch, data []byte) {
	offset := uint32(0)
	for {
		if int(offset)+12 > len(data) {
			break
		}
		nextOffset := *(*uint32)(unsafe.Pointer(&data[offset]))
		action := *(*uint32)(unsafe.Pointer(&data[offset+4]))
		nameLenBytes := *(*uint32)(unsafe.Pointer(&data[offset+8]))

		nameStart := int(offset) + 12
		nameEnd := nameStart + int(nameLenBytes)
		if nameEnd > len(data) || nameLenBytes%2 != 0 {
			break
		}

		u16 := unsafe.Slice((*uint16)(unsafe.Pointer(&data[nameStart])), nameLenBytes/2)
		relName := syscall.UTF16ToString(u16)
		baseKey := strings.ToLower(relName)
		fullPath := filepath.Join(dw.group.Dir, relName)

		if canonical, watched := dw.group.Files[baseKey]; watched {
			switch action {
			case winActionModified, winActionAdded, winActionRenamedNewName:
				w.updateSnapshot(dw, baseKey, canonical)
				w.debouncer.addModified(canonical)
			}
		} else if w.opts.WatchDirAdd && action == winActionAdded {
			// Verify the entry still exists after a short settle delay so
			// transient atomic-save temp files don't trigger spurious -d exits.
			settle := w.opts.Debounce
			if settle > 60*time.Millisecond {
				settle = 60 * time.Millisecond
			}
			w.debouncer.addDirAdded(fullPath, settle)
		}

		if nextOffset == 0 {
			break
		}
		offset += nextOffset
	}
}

func (w *win32Watcher) rescanOverflow(dw *dirWatch) {
	for baseKey, canonical := range dw.group.Files {
		info, err := os.Stat(canonical)
		if err != nil {
			continue
		}
		cur := fileStamp{size: info.Size(), modTime: info.ModTime().UnixNano()}
		prev, ok := dw.snapshot[baseKey]
		if !ok || prev != cur {
			dw.snapshot[baseKey] = cur
			w.debouncer.addModified(canonical)
		}
	}
}

func (w *win32Watcher) updateSnapshot(dw *dirWatch, baseKey, full string) {
	if info, err := os.Stat(full); err == nil {
		dw.snapshot[baseKey] = fileStamp{size: info.Size(), modTime: info.ModTime().UnixNano()}
	}
}

func (w *win32Watcher) emitError(err error) {
	select {
	case w.errors <- err:
	case <-w.stopCh:
	default:
	}
}

func openDirOverlapped(dir string) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	h, err := syscall.CreateFile(
		p,
		winFileListDirectory,
		winFileShareRead|winFileShareWrite|winFileShareDelete,
		nil,
		winOpenExisting,
		winFileFlagBackupSemantics|winFileFlagOverlapped,
		0,
	)
	if err != nil {
		return 0, err
	}
	return h, nil
}

func createEvent(manualReset, initialState bool) (syscall.Handle, error) {
	var mr, is uintptr
	if manualReset {
		mr = 1
	}
	if initialState {
		is = 1
	}
	r1, _, err := procCreateEventW.Call(0, mr, is, 0)
	if r1 == 0 {
		return 0, err
	}
	return syscall.Handle(r1), nil
}
