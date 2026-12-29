//go:build windows

package cli

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	enableVirtualTerminalProcessing = 0x0004
	keyEventType                    = 0x0001
	winWaitObject0                  = 0x00000000
	waitTimeoutMS                   = 100
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode       = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode       = kernel32.NewProc("SetConsoleMode")
	procReadConsoleInputW    = kernel32.NewProc("ReadConsoleInputW")
	procGetNumConsoleInputEv = kernel32.NewProc("GetNumberOfConsoleInputEvents")
	procWaitForSingleObject  = kernel32.NewProc("WaitForSingleObject")
)

type keyEventRecord struct {
	bKeyDown          int32
	wRepeatCount      uint16
	wVirtualKeyCode   uint16
	wVirtualScanCode  uint16
	unicodeChar       uint16
	dwControlKeyState uint32
}

type inputRecord struct {
	eventType uint16
	_         uint16
	event     [16]byte
}

func isConsoleHandle(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	ok, _, _ := procGetConsoleMode.Call(f.Fd(), uintptr(unsafe.Pointer(&mode)))
	return ok != 0
}

func enableVT(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	ok, _, _ := procGetConsoleMode.Call(f.Fd(), uintptr(unsafe.Pointer(&mode)))
	if ok == 0 {
		return false
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true
	}
	ok, _, _ = procSetConsoleMode.Call(f.Fd(), uintptr(mode|enableVirtualTerminalProcessing))
	return ok != 0
}

func clearScreen(out *os.File, level int) {
	if level <= 0 || !isConsoleHandle(out) {
		return
	}
	_ = enableVT(out)
	if level >= 2 {
		// Clear scrollback buffer + visible screen + move cursor home.
		_, _ = fmt.Fprint(out, "\x1b[3J\x1b[2J\x1b[H")
	} else {
		_, _ = fmt.Fprint(out, "\x1b[2J\x1b[H")
	}
}

type keyAction int

const (
	keyNone keyAction = iota
	keyRerun
	keyQuit
)

// startKeyReader opens CONIN$ (independent of redirected stdin) and emits
// Space/q actions until stop is closed. Returns nil if no console is attached.
func startKeyReader(stop <-chan struct{}) <-chan keyAction {
	p, err := syscall.UTF16PtrFromString("CONIN$")
	if err != nil {
		return nil
	}
	h, err := syscall.CreateFile(
		p,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE,
		nil,
		syscall.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return nil
	}

	var mode uint32
	if ok, _, _ := procGetConsoleMode.Call(uintptr(h), uintptr(unsafe.Pointer(&mode))); ok == 0 {
		_ = syscall.CloseHandle(h)
		return nil
	}

	ch := make(chan keyAction, 8)
	go func() {
		defer syscall.CloseHandle(h)
		defer close(ch)

		for {
			select {
			case <-stop:
				return
			default:
			}

			r, _, _ := procWaitForSingleObject.Call(uintptr(h), uintptr(waitTimeoutMS))
			if uint32(r) != winWaitObject0 {
				continue
			}

			var avail uint32
			ok, _, _ := procGetNumConsoleInputEv.Call(uintptr(h), uintptr(unsafe.Pointer(&avail)))
			if ok == 0 || avail == 0 {
				continue
			}

			var rec inputRecord
			var read uint32
			ok, _, _ = procReadConsoleInputW.Call(
				uintptr(h),
				uintptr(unsafe.Pointer(&rec)),
				1,
				uintptr(unsafe.Pointer(&read)),
			)
			if ok == 0 || read == 0 {
				continue
			}
			if rec.eventType != keyEventType {
				continue
			}

			ke := (*keyEventRecord)(unsafe.Pointer(&rec.event[0]))
			if ke.bKeyDown == 0 {
				continue
			}

			switch ke.unicodeChar {
			case ' ':
				select {
				case ch <- keyRerun:
				case <-stop:
					return
				}
			case 'q', 'Q':
				select {
				case ch <- keyQuit:
				case <-stop:
					return
				}
			}
		}
	}()
	return ch
}
