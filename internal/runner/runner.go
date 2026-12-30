package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrStopTimeout is returned in ExitResult.Err when Stop sends
// TerminateJobObject but the waiter goroutine has not yet observed process
// exit within the stop wait window. The waiter goroutine retains exclusive
// ownership of closing the process handle once WaitForSingleObject returns.
var ErrStopTimeout = errors.New("process did not exit within stop timeout; cleanup incomplete")

const defaultStopWaitTimeout = 3 * time.Second

// Package-level hooks for deterministic lifecycle unit tests.
var (
	waitForProcessFn = waitForProcess
	getExitCodeFn    = getExitCode
	closeHandleFn    = syscall.CloseHandle
	sendCtrlBreakFn  = sendCtrlBreak
)

// ShellMode controls how -s interprets the command string.
type ShellMode string

const (
	ShellAuto       ShellMode = "auto"
	ShellCmd        ShellMode = "cmd"
	ShellPowerShell ShellMode = "powershell"
	ShellPwsh       ShellMode = "pwsh"
)

// ParseShellMode validates a --shell flag value.
func ParseShellMode(s string) (ShellMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return ShellAuto, nil
	case "cmd":
		return ShellCmd, nil
	case "powershell":
		return ShellPowerShell, nil
	case "pwsh":
		return ShellPwsh, nil
	default:
		return "", fmt.Errorf("unsupported shell %q (expected auto, cmd, powershell, or pwsh)", s)
	}
}

// Config configures command construction and stdio routing.
type Config struct {
	Args      []string
	ShellMode bool
	Shell     ShellMode
	Dir       string
	Stdin     *os.File
	Stdout    *os.File
	Stderr    *os.File
}

// ExitResult describes how a managed child process terminated.
type ExitResult struct {
	ExitCode int
	Duration time.Duration
	Killed   bool
	Err      error
}

// Process represents a running child process tree bound to a Windows Job Object.
type Process struct {
	PID     uint32
	Command []string

	job     *jobObject
	proc    syscall.Handle
	started time.Time
	done    chan ExitResult

	mu     sync.Mutex
	killed bool
	closed bool

	stopWaitTimeout time.Duration
}

// Start launches the configured command inside a fresh Windows Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE. The child is created suspended, assigned
// to the job before executing a single instruction, and then resumed. This
// eliminates any race window where grandchildren could escape the job.
func Start(cfg Config, changedPath string) (*Process, error) {
	if len(cfg.Args) == 0 {
		return nil, fmt.Errorf("no command specified")
	}

	exePath, cmdLine, displayArgs, err := buildCommand(cfg, changedPath)
	if err != nil {
		return nil, err
	}

	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}

	var devNull *os.File
	stdinFile := cfg.Stdin
	if stdinFile == nil {
		devNull, err = os.OpenFile(os.DevNull, os.O_RDONLY, 0)
		if err != nil {
			job.close()
			return nil, err
		}
		stdinFile = devNull
	}
	stdoutFile := cfg.Stdout
	if stdoutFile == nil {
		stdoutFile = os.Stdout
	}
	stderrFile := cfg.Stderr
	if stderrFile == nil {
		stderrFile = os.Stderr
	}

	stdinDup, err := duplicateInheritable(syscall.Handle(stdinFile.Fd()))
	if devNull != nil {
		_ = devNull.Close()
	}
	if err != nil {
		job.close()
		return nil, fmt.Errorf("dup stdin: %w", err)
	}
	defer syscall.CloseHandle(stdinDup)

	stdoutDup, err := duplicateInheritable(syscall.Handle(stdoutFile.Fd()))
	if err != nil {
		job.close()
		return nil, fmt.Errorf("dup stdout: %w", err)
	}
	defer syscall.CloseHandle(stdoutDup)

	stderrDup, err := duplicateInheritable(syscall.Handle(stderrFile.Fd()))
	if err != nil {
		job.close()
		return nil, fmt.Errorf("dup stderr: %w", err)
	}
	defer syscall.CloseHandle(stderrDup)

	pi, err := createSuspendedProcess(exePath, cmdLine, cfg.Dir, stdinDup, stdoutDup, stderrDup)
	if err != nil {
		job.close()
		return nil, err
	}

	if err := job.assign(pi.Process); err != nil {
		terminateProcess(pi.Process, 1)
		_ = syscall.CloseHandle(pi.Thread)
		_ = syscall.CloseHandle(pi.Process)
		job.close()
		return nil, err
	}

	if err := resumeThread(pi.Thread); err != nil {
		_ = job.terminate(1)
		_ = syscall.CloseHandle(pi.Thread)
		_ = syscall.CloseHandle(pi.Process)
		job.close()
		return nil, err
	}
	_ = syscall.CloseHandle(pi.Thread)

	p := &Process{
		PID:     pi.ProcessId,
		Command: displayArgs,
		job:     job,
		proc:    pi.Process,
		started: time.Now(),
		done:    make(chan ExitResult, 1),
	}

	go p.waitLoop()
	return p, nil
}

func (p *Process) waitLoop() {
	waitForProcessFn(p.proc, winInfinite)
	dur := time.Since(p.started)
	code, err := getExitCodeFn(p.proc)

	// The waiter goroutine has exclusive ownership of closing p.proc strictly
	// after WaitForSingleObject returns. job.close() is serialized with
	// job.terminate() via jobObject's internal mutex.
	p.mu.Lock()
	killed := p.killed
	procHandle := p.proc
	p.proc = 0
	p.closed = true
	job := p.job
	p.mu.Unlock()

	if procHandle != 0 {
		_ = closeHandleFn(procHandle)
	}
	if job != nil {
		job.close()
	}

	p.done <- ExitResult{
		ExitCode: code,
		Duration: dur,
		Killed:   killed,
		Err:      err,
	}
	close(p.done)
}

// Done returns a channel that receives the process exit result exactly once.
func (p *Process) Done() <-chan ExitResult {
	return p.done
}

// Wait blocks until the process exits and returns its ExitResult.
func (p *Process) Wait() ExitResult {
	return <-p.done
}

// Stop gracefully terminates the child process group with CTRL_BREAK_EVENT,
// waits up to grace, and if still alive invokes TerminateJobObject to reap the
// entire process tree (including all grandchildren) with zero orphans.
func (p *Process) Stop(grace time.Duration) ExitResult {
	if p == nil {
		return ExitResult{}
	}

	// Fast path: already exited.
	select {
	case res, ok := <-p.done:
		if ok {
			return res
		}
		return ExitResult{}
	default:
	}

	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()

	if grace < 0 {
		grace = 0
	}

	// Attempt graceful CTRL_BREAK_EVENT to the child's process group.
	ctrlErr := sendCtrlBreakFn(p.PID)
	if ctrlErr == nil && grace > 0 {
		timer := time.NewTimer(grace)
		select {
		case res := <-p.done:
			timer.Stop()
			return res
		case <-timer.C:
		}
	}

	// Hard kill the entire Job Object tree. job.terminate is strictly
	// serialized with job.close via jobObject's internal mutex.
	p.mu.Lock()
	job := p.job
	p.mu.Unlock()
	if job != nil {
		_ = job.terminate(1)
	}

	// Wait for waitLoop to reap the handle and close the job. Never close
	// p.proc here because waitLoop may still be blocked in WaitForSingleObject.
	waitTimeout := p.stopWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultStopWaitTimeout
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case res := <-p.done:
		return res
	case <-timer.C:
		return ExitResult{
			ExitCode: 1,
			Duration: time.Since(p.started),
			Killed:   true,
			Err:      fmt.Errorf("%w (pid %d)", ErrStopTimeout, p.PID),
		}
	}
}

// buildCommand resolves executable path and command line string.
func buildCommand(cfg Config, changedPath string) (exePath, cmdLine string, display []string, err error) {
	if cfg.ShellMode {
		shellExe, shellKind, resolveErr := resolveShell(cfg.Shell)
		if resolveErr != nil {
			return "", "", nil, resolveErr
		}
		rawCmd := strings.Join(cfg.Args, " ")
		if changedPath != "" {
			rawCmd = replacePlaceholderShell(rawCmd, changedPath)
		}

		switch shellKind {
		case ShellCmd:
			// Preserve raw cmd.exe syntax so &&, |, %, quotes work verbatim.
			cmdLine = syscall.EscapeArg(shellExe) + " /c " + rawCmd
			display = []string{shellExe, "/c", rawCmd}
			return shellExe, cmdLine, display, nil
		case ShellPowerShell, ShellPwsh:
			args := []string{shellExe, "-NoProfile", "-NonInteractive", "-Command", rawCmd}
			return shellExe, joinArgs(args), args, nil
		default:
			return "", "", nil, fmt.Errorf("unknown shell kind %q", shellKind)
		}
	}

	// Direct execution mode (no shell).
	args := make([]string, len(cfg.Args))
	for i, a := range cfg.Args {
		if changedPath != "" && isPlaceholder(a) {
			args[i] = changedPath
		} else {
			args[i] = a
		}
	}

	exe, lookErr := exec.LookPath(args[0])
	if lookErr != nil {
		return "", "", nil, fmt.Errorf("command %q not found: %w", args[0], lookErr)
	}
	absExe, err := filepath.Abs(exe)
	if err != nil {
		absExe = exe
	}

	// .cmd / .bat batch scripts must be invoked through cmd.exe /c.
	ext := strings.ToLower(filepath.Ext(absExe))
	if ext == ".cmd" || ext == ".bat" {
		comspec := os.Getenv("COMSPEC")
		if comspec == "" {
			comspec = "cmd.exe"
		}
		comspecExe, err := exec.LookPath(comspec)
		if err != nil {
			return "", "", nil, err
		}
		inner := make([]string, len(args))
		inner[0] = syscall.EscapeArg(absExe)
		for i := 1; i < len(args); i++ {
			inner[i] = syscall.EscapeArg(args[i])
		}
		cmdLine = syscall.EscapeArg(comspecExe) + " /c " + strings.Join(inner, " ")
		return comspecExe, cmdLine, append([]string{comspecExe, "/c"}, args...), nil
	}

	cmdArgs := make([]string, len(args))
	cmdArgs[0] = absExe
	copy(cmdArgs[1:], args[1:])
	return absExe, joinArgs(cmdArgs), cmdArgs, nil
}

func resolveShell(mode ShellMode) (string, ShellMode, error) {
	switch mode {
	case "", ShellAuto, ShellCmd:
		comspec := os.Getenv("COMSPEC")
		if comspec == "" {
			comspec = "cmd.exe"
		}
		exe, err := exec.LookPath(comspec)
		if err != nil {
			return "", "", fmt.Errorf("cmd shell not found: %w", err)
		}
		return exe, ShellCmd, nil
	case ShellPwsh:
		exe, err := exec.LookPath("pwsh.exe")
		if err != nil {
			return "", "", fmt.Errorf("pwsh.exe not found: %w", err)
		}
		return exe, ShellPwsh, nil
	case ShellPowerShell:
		exe, err := exec.LookPath("powershell.exe")
		if err != nil {
			return "", "", fmt.Errorf("powershell.exe not found: %w", err)
		}
		return exe, ShellPowerShell, nil
	default:
		return "", "", fmt.Errorf("unsupported shell mode %q", mode)
	}
}

func isPlaceholder(arg string) bool {
	return arg == "/_" || arg == `\_`
}

func replacePlaceholderShell(cmd, path string) string {
	quoted := path
	if strings.ContainsAny(path, " \t") && !(strings.HasPrefix(path, `"`) && strings.HasSuffix(path, `"`)) {
		quoted = `"` + path + `"`
	}
	cmd = strings.ReplaceAll(cmd, "/_", quoted)
	cmd = strings.ReplaceAll(cmd, `\_`, quoted)
	return cmd
}

func joinArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = syscall.EscapeArg(a)
	}
	return strings.Join(parts, " ")
}

// RunCapture is a helper useful for tests that want stdout/stderr captured.
func RunCapture(cfg Config, changedPath string) (stdout, stderr string, res ExitResult, err error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return "", "", ExitResult{}, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return "", "", ExitResult{}, err
	}

	cfg.Stdout = outW
	cfg.Stderr = errW

	p, startErr := Start(cfg, changedPath)
	_ = outW.Close()
	_ = errW.Close()
	if startErr != nil {
		_ = outR.Close()
		_ = errR.Close()
		return "", "", ExitResult{}, startErr
	}

	var outBuf, errBuf strings.Builder
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&outBuf, outR)
		_ = outR.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&errBuf, errR)
		_ = errR.Close()
	}()

	res = p.Wait()
	wg.Wait()
	return outBuf.String(), errBuf.String(), res, nil
}
