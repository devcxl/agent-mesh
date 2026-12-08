//go:build windows

package sandbox

import (
	"fmt"
	"syscall"
	"unsafe"
)

// Job Object constants (winnt.h). Struct layout matches C on windows/amd64.
const (
	jobObjectExtendedLimitInformationClass uint32 = 9
	jobObjectLimitKillOnJobClose                  = 0x00002000
	processSetQuota                        uint32 = 0x0100
	processTerminate                       uint32 = 0x0001
	processQueryLimitedInformation         uint32 = 0x1000
)

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32.NewProc("TerminateJobObject")
)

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

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// jobObject wraps a Windows Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so
// every descendant process dies when the handle is closed (including node crash).
type jobObject struct {
	handle syscall.Handle
}

func newKillOnCloseJobObject() (*jobObject, error) {
	handle, _, callErr := procCreateJobObjectW.Call(0, 0)
	if handle == 0 {
		return nil, fmt.Errorf("sandbox: CreateJobObjectW: %w", windowsCallError(callErr))
	}
	job := &jobObject{handle: syscall.Handle(handle)}
	info := jobObjectExtendedLimitInformation{}
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	ok, _, setErr := procSetInformationJobObject.Call(
		uintptr(job.handle),
		uintptr(jobObjectExtendedLimitInformationClass),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(job.handle)
		return nil, fmt.Errorf("sandbox: SetInformationJobObject(KILL_ON_JOB_CLOSE): %w", windowsCallError(setErr))
	}
	return job, nil
}

// assignPID places an existing process (and all future children) into the job.
func (j *jobObject) assignPID(pid int) error {
	if j == nil || j.handle == 0 {
		return fmt.Errorf("sandbox: job object is closed")
	}
	if pid <= 0 {
		return fmt.Errorf("sandbox: invalid process id %d", pid)
	}
	process, err := syscall.OpenProcess(processSetQuota|processTerminate|processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("sandbox: OpenProcess(%d): %w", pid, err)
	}
	defer func() { _ = syscall.CloseHandle(process) }()
	ok, _, callErr := procAssignProcessToJobObject.Call(uintptr(j.handle), uintptr(process))
	if ok == 0 {
		return fmt.Errorf("sandbox: AssignProcessToJobObject(%d): %w", pid, windowsCallError(callErr))
	}
	return nil
}

// terminate kills every process currently in the job.
func (j *jobObject) terminate() error {
	if j == nil || j.handle == 0 {
		return nil
	}
	ok, _, callErr := procTerminateJobObject.Call(uintptr(j.handle), 1)
	if ok == 0 {
		return fmt.Errorf("sandbox: TerminateJobObject: %w", windowsCallError(callErr))
	}
	return nil
}

// close releases the handle; KILL_ON_JOB_CLOSE terminates any survivors.
func (j *jobObject) close() error {
	if j == nil || j.handle == 0 {
		return nil
	}
	handle := j.handle
	j.handle = 0
	return syscall.CloseHandle(handle)
}

// probeJobObjectSupport reports whether Job Object creation and limit configuration work.
func probeJobObjectSupport() bool {
	job, err := newKillOnCloseJobObject()
	if err != nil {
		return false
	}
	_ = job.close()
	return true
}

// windowsCallError converts the Errno returned by LazyProc.Call into a useful error.
func windowsCallError(err error) error {
	if errno, ok := err.(syscall.Errno); ok {
		if errno == 0 {
			return syscall.EINVAL
		}
		return errno
	}
	if err == nil {
		return syscall.EINVAL
	}
	return err
}
