package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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
