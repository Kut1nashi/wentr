package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "wentr.exe")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/wentr")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return bin
}

func isPIDAlive(pid uint32) bool {
	const processQueryLimitedInfo = 0x1000
	const stillActive = 259
	h, err := syscall.OpenProcess(processQueryLimitedInfo, false, pid)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

func TestParseArgs_CombinedAndPassThrough(t *testing.T) {
	opts, err := ParseArgs([]string{
		"-ccrpz", "-n",
		"--debounce", "120ms",
		"--grace=250ms",
		"--shell", "pwsh",
		"--json-events",
		"--ignore-missing",
		"go", "test", "-v", "./...",
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	if opts.ClearScreen != 2 {
		t.Fatalf("expected ClearScreen=2, got %d", opts.ClearScreen)
	}
	if !opts.Restart || !opts.Postpone || !opts.OneShot || !opts.NonInteractive || !opts.JSONEvents || !opts.IgnoreMissing {
		t.Fatalf("unexpected bool flags: %+v", opts)
	}
	if opts.Debounce != 120*time.Millisecond || opts.Grace != 250*time.Millisecond {
		t.Fatalf("unexpected durations: debounce=%s grace=%s", opts.Debounce, opts.Grace)
	}
	if opts.Shell != "pwsh" {
		t.Fatalf("expected shell=pwsh, got %q", opts.Shell)
	}
	// "-v" after "go test" MUST pass through to the command.
	wantCmd := []string{"go", "test", "-v", "./..."}
	if strings.Join(opts.Command, "|") != strings.Join(wantCmd, "|") {
		t.Fatalf("expected command %v, got %v", wantCmd, opts.Command)
	}
}

func TestE2E_PostponeOneShotExitCodeAndJSONEvents(t *testing.T) {
	bin := buildTestBinary(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "trigger.txt")
	marker := filepath.Join(dir, "ran.txt")
	if err := os.WriteFile(target, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(
		bin,
		"-p", "-z", "-n", "-s",
		"--debounce", "50ms",
		"--json-events",
		fmt.Sprintf("echo /_ > \"%s\" && exit /b 9", marker),
	)
	cmd.Stdin = strings.NewReader(target + "\n")
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Because of -p, marker must NOT exist yet.
	time.Sleep(250 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		_ = cmd.Process.Kill()
		t.Fatalf("command ran prematurely despite -p (marker exists)")
	}

	// Modify watched file to trigger execution.
	if err := os.WriteFile(target, []byte("changed"), 0o644); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}

	err := cmd.Wait()
	exitCode := cmd.ProcessState.ExitCode()
	if err == nil || exitCode != 9 {
		t.Fatalf("expected exit code 9 from -z, got %d (err=%v)\nstderr:\n%s", exitCode, err, stderrBuf.String())
	}

	// Verify /_ placeholder was replaced with the real target path.
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("marker file not created: %v", err)
	}
	if !strings.Contains(strings.ToLower(string(data)), strings.ToLower(target)) {
		t.Fatalf("expected marker to contain %q, got %q", target, string(data))
	}

	// Verify --json-events output contains valid JSONL records.
	lines := strings.Split(strings.TrimSpace(stderrBuf.String()), "\n")
	seenTypes := map[string]bool{}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec EventRecord
		if jErr := json.Unmarshal([]byte(line), &rec); jErr != nil {
			t.Fatalf("invalid JSON event line %q: %v", line, jErr)
		}
		seenTypes[rec.Type] = true
	}
	for _, want := range []string{"start", "change", "run_start", "run_exit", "exit"} {
		if !seenTypes[want] {
			t.Fatalf("missing JSON event type %q in %v", want, seenTypes)
		}
	}
}

func TestE2E_DirWatchExitCode2(t *testing.T) {
	bin := buildTestBinary(t)
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(existing, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "-d", "-p", "-n", "--debounce", "40ms", "cmd.exe", "/c", "echo", "hi")
	cmd.Stdin = strings.NewReader(existing + "\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	time.Sleep(150 * time.Millisecond)

	newFile := filepath.Join(dir, "new_file.txt")
	if err := os.WriteFile(newFile, []byte("hello"), 0o644); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-done:
		if code := cmd.ProcessState.ExitCode(); code != 2 {
			t.Fatalf("expected exit code 2 for -d, got %d", code)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("timed out waiting for wentr -d to exit with code 2")
	}
}

func TestE2E_RestartJobObjectZeroOrphans(t *testing.T) {
	bin := buildTestBinary(t)
	watchDir := t.TempDir()
	stateDir := t.TempDir() // Separate dir so PID files don't trigger -d.

	target := filepath.Join(watchDir, "server.cfg")
	if err := os.WriteFile(target, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	pidLog := filepath.Join(stateDir, "pids.log")

	// Service script: spawns a grandchild powershell TCP listener on 127.0.0.1:0,
	// appends grandchild PID to pidLog, and blocks.
	gcScript := "$l=[System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback,0);$l.Start();Start-Sleep -Seconds 120"
	parentScript := fmt.Sprintf(
		`$gc = Start-Process -FilePath powershell.exe -ArgumentList '-NoProfile','-Command','%s' -WindowStyle Hidden -PassThru; ` +
			`Add-Content -Path '%s' -Value $gc.Id; ` +
			`Start-Sleep -Seconds 120`,
		gcScript,
		strings.ReplaceAll(pidLog, `'`, `''`),
	)

	cmd := exec.Command(
		bin,
		"-r", "-d", "-n", "-s",
		"--shell", "powershell",
		"--debounce", "60ms",
		"--grace", "150ms",
		parentScript,
	)
	cmd.Stdin = strings.NewReader(target + "\n")
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	readPIDs := func() []uint32 {
		data, err := os.ReadFile(pidLog)
		if err != nil {
			return nil
		}
		var pids []uint32
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if n, err := strconv.Atoi(line); err == nil && n > 0 {
				pids = append(pids, uint32(n))
			}
		}
		return pids
	}

	waitPIDCount := func(want int, timeout time.Duration) []uint32 {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			pids := readPIDs()
			if len(pids) >= want {
				return pids
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		t.Fatalf("expected at least %d grandchild PIDs, got %v\nstderr:\n%s", want, readPIDs(), stderrBuf.String())
		return nil
	}

	// 1. Wait for first grandchild to start.
	pids := waitPIDCount(1, 10*time.Second)
	pid1 := pids[0]
	if !isPIDAlive(pid1) {
		_ = cmd.Process.Kill()
		t.Fatalf("expected grandchild #1 (PID %d) to be alive", pid1)
	}

	// 2. Trigger -r reload by modifying watched file.
	if err := os.WriteFile(target, []byte("v2"), 0o644); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}

	// 3. Wait for second grandchild to start.
	pids = waitPIDCount(2, 10*time.Second)
	pid2 := pids[1]
	if pid2 == pid1 {
		_ = cmd.Process.Kill()
		t.Fatalf("expected new grandchild PID after reload, got same PID %d", pid2)
	}

	// Verify grandchild #1 was reaped by Job Object.
	deadDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadDeadline) && isPIDAlive(pid1) {
		time.Sleep(50 * time.Millisecond)
	}
	if isPIDAlive(pid1) {
		_ = cmd.Process.Kill()
		t.Fatalf("grandchild #1 (PID %d) survived -r reload!", pid1)
	}

	// 4. Trigger -d exit by adding a new file in watchDir.
	if err := os.WriteFile(filepath.Join(watchDir, "trigger_exit.txt"), []byte("bye"), 0o644); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}

	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 2 {
		t.Fatalf("expected exit code 2 after -d, got %d (err=%v)", cmd.ProcessState.ExitCode(), err)
	}

	// Verify grandchild #2 is also completely reaped (zero orphans).
	deadDeadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadDeadline) && isPIDAlive(pid2) {
		time.Sleep(50 * time.Millisecond)
	}
	if isPIDAlive(pid2) {
		t.Fatalf("grandchild #2 (PID %d) survived wentr exit!", pid2)
	}
}

func TestE2E_NonRestartQueuesSaveDuringRun(t *testing.T) {
	bin := buildTestBinary(t)
	watchDir := t.TempDir()
	stateDir := t.TempDir()

	target := filepath.Join(watchDir, "code.txt")
	if err := os.WriteFile(target, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	runsLog := filepath.Join(stateDir, "runs.log")
	startedFlag := filepath.Join(stateDir, "started.flag")

	// Signal as soon as the first run starts executing, then sleep 450ms so a save
	// mid-run is guaranteed to arrive after ReadDirectoryChangesW is active and while active != nil.
	psScript := fmt.Sprintf(
		`Set-Content -Path '%s' -Value '1' -NoNewline; Start-Sleep -Milliseconds 450; $c = Get-Content -Raw -Path '%s'; Add-Content -Path '%s' -Value $c.Trim()`,
		strings.ReplaceAll(startedFlag, `'`, `''`),
		strings.ReplaceAll(target, `'`, `''`),
		strings.ReplaceAll(runsLog, `'`, `''`),
	)

	cmd := exec.Command(
		bin,
		"-d", "-n", "-s",
		"--shell", "powershell",
		"--debounce", "40ms",
		psScript,
	)
	cmd.Stdin = strings.NewReader(target + "\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Wait deterministically until run #1 has entered the script body.
	startDeadline := time.Now().Add(10 * time.Second)
	started := false
	for time.Now().Before(startDeadline) {
		if _, err := os.Stat(startedFlag); err == nil {
			started = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !started {
		_ = cmd.Process.Kill()
		t.Fatal("initial run never created started.flag")
	}

	// Modify file while run #1 is sleeping inside its 450ms window.
	if err := os.WriteFile(target, []byte("v2"), 0o644); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}

	// Wait until 2 runs have been logged (initial + queued rerun).
	deadline := time.Now().Add(15 * time.Second)
	var lines []string
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(runsLog)
		if err == nil {
			raw := strings.TrimSpace(string(data))
			if raw != "" {
				lines = strings.Split(raw, "\n")
				if len(lines) >= 2 {
					break
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Exit cleanly via -d.
	_ = os.WriteFile(filepath.Join(watchDir, "done.txt"), []byte("exit"), 0o644)
	_ = cmd.Wait()

	if len(lines) < 2 {
		t.Fatalf("expected queued re-run after mid-run save, got %d run(s): %v", len(lines), lines)
	}
}
