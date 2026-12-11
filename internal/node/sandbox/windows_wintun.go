//go:build windows

package sandbox

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// WintunPrivilegeStatus reports whether this node can create the WireGuard Wintun adapter.
type WintunPrivilegeStatus struct {
	DriverPresent  bool
	ServicePresent bool
	Elevated       bool
	Ready          bool
	Reason         string
}

var (
	// IsUserAnAdmin is exported by shell32.dll, not kernel32.dll. Loading it from
	// the wrong module silently fails and reports "not elevated" on every host.
	shell32                = syscall.NewLazyDLL("shell32.dll")
	procIsUserAnAdmin      = shell32.NewProc("IsUserAnAdmin")
	procOpenSCManagerW     = advapi32.NewProc("OpenSCManagerW")
	procOpenServiceW       = advapi32.NewProc("OpenServiceW")
	procCloseServiceHandle = advapi32.NewProc("CloseServiceHandle")
)

const (
	scManagerConnect   uint32 = 0x0001
	serviceQueryStatus uint32 = 0x0004
)

// CheckWintunPrivileges inspects the host for the Wintun driver, WireGuard tunnel service and
// Administrator rights. It never changes host state.
func CheckWintunPrivileges() WintunPrivilegeStatus {
	status := WintunPrivilegeStatus{
		DriverPresent:  wintunDriverPresent(),
		ServicePresent: wintunServicePresent(),
		Elevated:       isElevated(),
	}
	switch {
	case !status.DriverPresent:
		status.Reason = "wintun.dll not found in System32 or next to agent-node.exe; install Wintun from https://www.wintun.net/ or use the 443/TCP WSS fallback"
	case !status.Elevated:
		status.Reason = "agent-node must run elevated (LocalSystem) to create the Wintun adapter"
	default:
		status.Ready = true
	}
	return status
}

// RequireWintunPrivileges returns nil when the Wintun adapter can be created, or a descriptive
// error otherwise. Callers can fall back to the WSS control plane instead of aborting.
func RequireWintunPrivileges() error {
	status := CheckWintunPrivileges()
	if status.Ready {
		return nil
	}
	return &WintunUnavailableError{Status: status}
}

// WintunUnavailableError carries the probed privilege status.
type WintunUnavailableError struct {
	Status WintunPrivilegeStatus
}

func (e *WintunUnavailableError) Error() string {
	return "sandbox: wintun unavailable: " + e.Status.Reason
}

func wintunDriverPresent() bool {
	if root := os.Getenv("SystemRoot"); root != "" {
		if fileExists(filepath.Join(root, "System32", "wintun.dll")) {
			return true
		}
	}
	if exe, err := os.Executable(); err == nil {
		if fileExists(filepath.Join(filepath.Dir(exe), "wintun.dll")) {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func wintunServicePresent() bool {
	// WireGuard for Windows registers one tunnel service per interface.
	for _, name := range []string{"WireGuardTunnel$agentmesh", "wintun"} {
		if serviceExists(name) {
			return true
		}
	}
	return false
}

func serviceExists(name string) bool {
	if err := procOpenSCManagerW.Find(); err != nil {
		return false
	}
	scm, _, _ := procOpenSCManagerW.Call(0, 0, uintptr(scManagerConnect))
	if scm == 0 {
		return false
	}
	defer func() { _, _, _ = procCloseServiceHandle.Call(scm) }()
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return false
	}
	handle, _, _ := procOpenServiceW.Call(scm, uintptr(unsafe.Pointer(namePtr)), uintptr(serviceQueryStatus))
	if handle == 0 {
		return false
	}
	_, _, _ = procCloseServiceHandle.Call(handle)
	return true
}

func isElevated() bool {
	if err := procIsUserAnAdmin.Find(); err != nil {
		return false
	}
	ok, _, _ := procIsUserAnAdmin.Call()
	return ok != 0
}

// platformWindowsCapabilities probes Job Objects, AppContainer, Wintun and elevation.
func platformWindowsCapabilities() WindowsCapabilities {
	caps := WindowsCapabilities{
		Platform:     true,
		JobObjects:   probeJobObjectSupport(),
		AppContainer: probeAppContainerSupport(),
		WintunLoaded: wintunDriverPresent(),
		Elevated:     isElevated(),
	}
	if !caps.JobObjects {
		caps.Warnings = append(caps.Warnings, "CreateJobObject probe failed")
	}
	if !caps.AppContainer {
		caps.Warnings = append(caps.Warnings, "CreateAppContainerProfile probe failed")
	}
	return caps
}
