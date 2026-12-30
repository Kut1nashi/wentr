//go:build windows

package runner

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	jobObjectLimitBreakawayOK         = 0x00000800

	createSuspended        = 0x00000004
	createNewProcessGroup  = 0x00000200
	createUnicodeEnv       = 0x00000400
	startfUseStdHandles    = 0x00000100
	ctrlBreakEvent         = 1
	duplicateSameAccess    = 0x00000002
	waitObject0            = 0x00000000
	waitTimeout            = 0x00000102
	winInfinite            = 0xFFFFFFFF
)

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW           = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject    = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject   = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject         = kernel32.NewProc("TerminateJobObject")
	procResumeThread               = kernel32.NewProc("ResumeThread")
	procGenerateConsoleCtrlEvent   = kernel32.NewProc("GenerateConsoleCtrlEvent")
	procDuplicateHandle            = kernel32.NewProc("DuplicateHandle")
	procGetCurrentProcess          = kernel32.NewProc("GetCurrentProcess")
	procCreateProcessW             = kernel32.NewProc("CreateProcessW")
	procWaitForSingleObject        = kernel32.NewProc("WaitForSingleObject")
	procGetExitCodeProcess         = kernel32.NewProc("GetExitCodeProcess")
	procTerminateProcess           = kernel32.NewProc("TerminateProcess")
)

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectExtendedLimitInformationStruct struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

var errJobClosed = errors.New("job object is closed")

type jobObject struct {
	mu     sync.Mutex
	handle syscall.Handle
}

func newKillOnCloseJob() (*jobObject, error) {
	h, _, err := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return nil, fmt.Errorf("CreateJobObjectW: %w", err)
	}

	var info jobObjectExtendedLimitInformationStruct
	// Enforce strict containment: do not enable JOB_OBJECT_LIMIT_BREAKAWAY_OK so
	// grandchildren cannot escape the job object and leak after reload/exit.
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose

	ok, _, err := procSetInformationJobObject.Call(
		h,
		jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(syscall.Handle(h))
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &jobObject{handle: syscall.Handle(h)}, nil
}

func (j *jobObject) assign(proc syscall.Handle) error {
	if j == nil {
		return errJobClosed
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return errJobClosed
	}
	ok, _, err := procAssignProcessToJobObject.Call(uintptr(j.handle), uintptr(proc))
	if ok == 0 {
		return fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	return nil
}

func (j *jobObject) terminate(exitCode uint32) error {
	if j == nil {
		return errJobClosed
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return errJobClosed
	}
	ok, _, err := procTerminateJobObject.Call(uintptr(j.handle), uintptr(exitCode))
	if ok == 0 {
		return fmt.Errorf("TerminateJobObject: %w", err)
	}
	return nil
}

func (j *jobObject) close() {
	if j == nil {
		return
	}
	j.mu.Lock()
	h := j.handle
	j.handle = 0
	j.mu.Unlock()
	if h != 0 {
		_ = syscall.CloseHandle(h)
	}
}

func resumeThread(thread syscall.Handle) error {
	r, _, err := procResumeThread.Call(uintptr(thread))
	if uint32(r) == 0xFFFFFFFF {
		return fmt.Errorf("ResumeThread: %w", err)
	}
	return nil
}

func sendCtrlBreak(pid uint32) error {
	ok, _, err := procGenerateConsoleCtrlEvent.Call(ctrlBreakEvent, uintptr(pid))
	if ok == 0 {
		return err
	}
	return nil
}

func duplicateInheritable(src syscall.Handle) (syscall.Handle, error) {
	curProc, _, _ := procGetCurrentProcess.Call()
	var dup syscall.Handle
	ok, _, err := procDuplicateHandle.Call(
		curProc,
		uintptr(src),
		curProc,
		uintptr(unsafe.Pointer(&dup)),
		0,
		1, // bInheritHandle = TRUE
		duplicateSameAccess,
	)
	if ok == 0 {
		return 0, fmt.Errorf("DuplicateHandle: %w", err)
	}
	return dup, nil
}

func createSuspendedProcess(
	exePath string,
	cmdLine string,
	dir string,
	stdinH, stdoutH, stderrH syscall.Handle,
) (syscall.ProcessInformation, error) {
	var appPtr *uint16
	var err error
	if exePath != "" {
		appPtr, err = syscall.UTF16PtrFromString(exePath)
		if err != nil {
			return syscall.ProcessInformation{}, err
		}
	}
	cmdLineUTF16, err := syscall.UTF16FromString(cmdLine)
	if err != nil {
		return syscall.ProcessInformation{}, err
	}
	var dirPtr *uint16
	if dir != "" {
		dirPtr, err = syscall.UTF16PtrFromString(dir)
		if err != nil {
			return syscall.ProcessInformation{}, err
		}
	}

	var si syscall.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = startfUseStdHandles
	si.StdInput = stdinH
	si.StdOutput = stdoutH
	si.StdErr = stderrH

	var pi syscall.ProcessInformation
	flags := uint32(createNewProcessGroup | createSuspended)

	ok, _, callErr := procCreateProcessW.Call(
		uintptr(unsafe.Pointer(appPtr)),
		uintptr(unsafe.Pointer(&cmdLineUTF16[0])),
		0,
		0,
		1, // bInheritHandles = TRUE
		uintptr(flags),
		0, // inherit parent environment
		uintptr(unsafe.Pointer(dirPtr)),
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	if ok == 0 {
		return syscall.ProcessInformation{}, fmt.Errorf("CreateProcessW(%q): %w", cmdLine, callErr)
	}
	return pi, nil
}

func waitForProcess(h syscall.Handle, timeoutMS uint32) uint32 {
	r, _, _ := procWaitForSingleObject.Call(uintptr(h), uintptr(timeoutMS))
	return uint32(r)
}

func getExitCode(h syscall.Handle) (int, error) {
	var code uint32
	ok, _, err := procGetExitCodeProcess.Call(uintptr(h), uintptr(unsafe.Pointer(&code)))
	if ok == 0 {
		return -1, err
	}
	return int(code), nil
}

func terminateProcess(h syscall.Handle, code uint32) {
	_, _, _ = procTerminateProcess.Call(uintptr(h), uintptr(code))
}
