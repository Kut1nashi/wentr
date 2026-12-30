package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestJobObjectStructSize(t *testing.T) {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if got := unsafe.Sizeof(jobObjectExtendedLimitInformationStruct{}); got != 144 {
			t.Fatalf("expected sizeof(JOBOBJECT_EXTENDED_LIMIT_INFORMATION)=144 on 64-bit Windows, got %d", got)
		}
	}
}

func isProcessAlive(pid uint32) bool {
	const processQueryLimitedInfo = 0x1000
	h, err := syscall.OpenProcess(processQueryLimitedInfo, false, pid)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	code, err := getExitCode(h)
	if err != nil {
		return false
	}
	const stillActive = 259
	return code == stillActive
}

func TestRunner_ShellModeAndExitCode(t *testing.T) {
	stdout, _, res, err := RunCapture(Config{
		Args:      []string{"echo hello_wentr && exit /b 7"},
		ShellMode: true,
		Shell:     ShellCmd,
	}, "")
	if err != nil {
		t.Fatalf("RunCapture failed: %v", err)
	}
	if !strings.Contains(stdout, "hello_wentr") {
		t.Fatalf("expected stdout to contain hello_wentr, got %q", stdout)
	}
	if res.ExitCode != 7 {
		t.Fatalf("expected exit code 7, got %d", res.ExitCode)
	}
}

func TestRunner_PlaceholderSubstitution(t *testing.T) {
	target := `C:\tmp\sample file.txt`
	stdout, _, res, err := RunCapture(Config{
		Args:      []string{"cmd.exe", "/c", "echo", "/_"},
		ShellMode: false,
	}, target)
	if err != nil {
		t.Fatalf("RunCapture failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", res.ExitCode)
	}
	if !strings.Contains(stdout, target) {
		t.Fatalf("expected stdout to contain %q, got %q", target, stdout)
	}
}

func TestRunner_JobObjectKillsGrandchildTree(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")

	// Parent powershell spawns a grandchild powershell that writes its PID and sleeps for 120s.
	psScript := fmt.Sprintf(
		`$gc = Start-Process -FilePath powershell.exe -ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 120' -WindowStyle Hidden -PassThru; ` +
			`Set-Content -Path '%s' -Value $gc.Id -NoNewline; ` +
			`Start-Sleep -Seconds 120`,
		strings.ReplaceAll(pidFile, `'`, `''`),
	)

	proc, err := Start(Config{
		Args:      []string{psScript},
		ShellMode: true,
		Shell:     ShellPowerShell,
	}, "")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for grandchild PID file to appear.
	var grandchildPID uint32
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidFile)
		if err == nil && len(strings.TrimSpace(string(data))) > 0 {
			n, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if convErr == nil && n > 0 {
				grandchildPID = uint32(n)
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if grandchildPID == 0 {
		proc.Stop(200 * time.Millisecond)
		t.Fatal("grandchild PID file was not written in time")
	}

	if !isProcessAlive(grandchildPID) {
		proc.Stop(200 * time.Millisecond)
		t.Fatalf("expected grandchild PID %d to be alive before Stop()", grandchildPID)
	}

	// Stop should kill the entire Job Object tree (parent + grandchild).
	proc.Stop(150 * time.Millisecond)

	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if !isProcessAlive(grandchildPID) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild PID %d is still alive after Job Object Stop()", grandchildPID)
}

func TestStopTimeout_DoesNotCloseHandleWhileWaiting(t *testing.T) {
	origWait := waitForProcessFn
	origExitCode := getExitCodeFn
	origClose := closeHandleFn
	origCtrlBreak := sendCtrlBreakFn
	t.Cleanup(func() {
		waitForProcessFn = origWait
		getExitCodeFn = origExitCode
		closeHandleFn = origClose
		sendCtrlBreakFn = origCtrlBreak
	})

	const fakeHandle = syscall.Handle(0x12345)
	waitEntered := make(chan struct{})
	releaseWait := make(chan struct{})
	var waitReturned atomic.Bool
	var closeCount atomic.Int32
	var closedBeforeWaitReturn atomic.Bool

	waitForProcessFn = func(h syscall.Handle, timeoutMS uint32) uint32 {
		close(waitEntered)
		<-releaseWait
		waitReturned.Store(true)
		return waitObject0
	}
	getExitCodeFn = func(h syscall.Handle) (int, error) {
		return 42, nil
	}
	closeHandleFn = func(h syscall.Handle) error {
		if h == fakeHandle {
			if !waitReturned.Load() {
				closedBeforeWaitReturn.Store(true)
			}
			closeCount.Add(1)
		}
		return nil
	}
	sendCtrlBreakFn = func(pid uint32) error {
		return errors.New("simulated no console")
	}

	job, err := newKillOnCloseJob()
	if err != nil {
		t.Fatalf("newKillOnCloseJob: %v", err)
	}

	p := &Process{
		PID:             99999,
		job:             job,
		proc:            fakeHandle,
		started:         time.Now(),
		done:            make(chan ExitResult, 1),
		stopWaitTimeout: 80 * time.Millisecond,
	}
	go p.waitLoop()
	<-waitEntered

	res := p.Stop(0)
	if !errors.Is(res.Err, ErrStopTimeout) {
		close(releaseWait)
		t.Fatalf("expected ErrStopTimeout, got %v", res.Err)
	}
	if got := closeCount.Load(); got != 0 {
		close(releaseWait)
		t.Fatalf("process handle closed %d times while WaitForSingleObject was still blocked", got)
	}

	// Now unblock waitLoop and verify exclusive single close after wait returns.
	close(releaseWait)
	final := p.Wait()
	if final.ExitCode != 42 {
		t.Fatalf("expected final exit code 42, got %d", final.ExitCode)
	}
	if !final.Killed {
		t.Fatal("expected final Killed=true")
	}
	if closedBeforeWaitReturn.Load() {
		t.Fatal("process handle was closed before WaitForSingleObject returned")
	}
	if got := closeCount.Load(); got != 1 {
		t.Fatalf("expected process handle closed exactly once, got %d", got)
	}
}

func TestStopVsNaturalExit_NoDoubleClose(t *testing.T) {
	origWait := waitForProcessFn
	origExitCode := getExitCodeFn
	origClose := closeHandleFn
	origCtrlBreak := sendCtrlBreakFn
	t.Cleanup(func() {
		waitForProcessFn = origWait
		getExitCodeFn = origExitCode
		closeHandleFn = origClose
		sendCtrlBreakFn = origCtrlBreak
	})

	sendCtrlBreakFn = func(pid uint32) error { return nil }
	getExitCodeFn = func(h syscall.Handle) (int, error) { return 0, nil }

	for iter := 0; iter < 50; iter++ {
		fakeHandle := syscall.Handle(0x20000 + iter)
		releaseWait := make(chan struct{})
		var closeCount atomic.Int32
		var waitReturned atomic.Bool
		var closedEarly atomic.Bool

		waitForProcessFn = func(h syscall.Handle, timeoutMS uint32) uint32 {
			<-releaseWait
			waitReturned.Store(true)
			return waitObject0
		}
		closeHandleFn = func(h syscall.Handle) error {
			if h == fakeHandle {
				if !waitReturned.Load() {
					closedEarly.Store(true)
				}
				closeCount.Add(1)
			}
			return nil
		}

		job, err := newKillOnCloseJob()
		if err != nil {
			t.Fatalf("iter %d: newKillOnCloseJob: %v", iter, err)
		}

		p := &Process{
			PID:             uint32(10000 + iter),
			job:             job,
			proc:            fakeHandle,
			started:         time.Now(),
			done:            make(chan ExitResult, 1),
			stopWaitTimeout: 500 * time.Millisecond,
		}

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			p.waitLoop()
		}()
		go func() {
			defer wg.Done()
			_ = p.Stop(0)
		}()
		go func() {
			defer wg.Done()
			close(releaseWait)
		}()
		wg.Wait()

		// Calling terminate/close again after waitLoop finishes must be safe no-ops.
		if err := job.terminate(1); !errors.Is(err, errJobClosed) {
			t.Fatalf("iter %d: expected errJobClosed after close, got %v", iter, err)
		}
		job.close()

		if closedEarly.Load() {
			t.Fatalf("iter %d: process handle closed before WaitForSingleObject returned", iter)
		}
		if got := closeCount.Load(); got != 1 {
			t.Fatalf("iter %d: expected process handle closed exactly once, got %d", iter, got)
		}
	}
}
