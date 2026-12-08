//go:build windows

package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	userenv  = syscall.NewLazyDLL("userenv.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")

	procCreateAppContainerProfile                 = userenv.NewProc("CreateAppContainerProfile")
	procDeleteAppContainerProfile                 = userenv.NewProc("DeleteAppContainerProfile")
	procDeriveAppContainerSidFromAppContainerName = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
	procConvertSidToStringSidW                    = advapi32.NewProc("ConvertSidToStringSidW")
	procLocalFree                                 = kernel32.NewProc("LocalFree")
	procFreeSid                                   = advapi32.NewProc("FreeSid")
)

// AppContainerProfileName is the stable profile reused by every sandboxed tool
// invocation on the node. Per-worktree paths are granted to its SID explicitly.
const AppContainerProfileName = "agent-mesh-node"

// appContainerProfileCache ensures the profile is created once per process.
var appContainerProfileCache struct {
	mu      sync.Mutex
	profile *AppContainerProfile
	err     error
}

// EnsureAppContainerProfile returns the node's AppContainer profile, creating it
// (or deriving the SID of an existing profile) on first use.
func EnsureAppContainerProfile() (*AppContainerProfile, error) {
	appContainerProfileCache.mu.Lock()
	defer appContainerProfileCache.mu.Unlock()
	if appContainerProfileCache.profile != nil || appContainerProfileCache.err != nil {
		return appContainerProfileCache.profile, appContainerProfileCache.err
	}
	profile, err := CreateAppContainerProfile(
		AppContainerProfileName,
		"agent-mesh sandbox",
		"Per-invocation tool sandbox for agent-mesh agent-node",
	)
	if err != nil {
		appContainerProfileCache.err = err
		return nil, err
	}
	appContainerProfileCache.profile = profile
	return profile, nil
}

// windowsSID is an opaque PSID returned by userenv.
type windowsSID struct{}

// AppContainerProfile is a named AppContainer capability SID used to run tools in a
// low-integrity, capability-restricted token.
type AppContainerProfile struct {
	Name string
	SID  string
}

// ErrAppContainerUnsupported is returned when userenv.dll does not expose AppContainer APIs
// (pre-Windows 8 hosts) or profile creation is denied.
var ErrAppContainerUnsupported = errors.New("sandbox: AppContainer profiles are unavailable on this host")

// CreateAppContainerProfile creates (or opens) a named AppContainer profile and returns its
// capability SID. The caller owns the profile and should call DeleteAppContainerProfile when
// provisioning is torn down.
func CreateAppContainerProfile(name, displayName, description string) (*AppContainerProfile, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("sandbox: appcontainer profile name is required")
	}
	if err := procCreateAppContainerProfile.Find(); err != nil {
		return nil, ErrAppContainerUnsupported
	}
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	displayPtr, err := syscall.UTF16PtrFromString(displayName)
	if err != nil {
		return nil, err
	}
	descPtr, err := syscall.UTF16PtrFromString(description)
	if err != nil {
		return nil, err
	}
	var sid *windowsSID
	hr, _, _ := procCreateAppContainerProfile.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(displayPtr)),
		uintptr(unsafe.Pointer(descPtr)),
		0, // no capabilities
		0,
		uintptr(unsafe.Pointer(&sid)),
	)
	if int32(hr) < 0 { // HRESULT failure
		// HRESULT_FROM_WIN32(ERROR_ALREADY_EXISTS): reuse the existing profile.
		if uint32(hr) == 0x800700B7 {
			sidString, deriveErr := DeriveAppContainerSID(name)
			if deriveErr != nil {
				return nil, deriveErr
			}
			return &AppContainerProfile{Name: name, SID: sidString}, nil
		}
		return nil, fmt.Errorf("sandbox: CreateAppContainerProfile(%q): HRESULT 0x%08x", name, uint32(hr))
	}
	sidString, err := sidToString(sid)
	freeSID(sid)
	if err != nil {
		return nil, err
	}
	return &AppContainerProfile{Name: name, SID: sidString}, nil
}

// DeriveAppContainerSID resolves an existing profile name to its capability SID.
func DeriveAppContainerSID(name string) (string, error) {
	if err := procDeriveAppContainerSidFromAppContainerName.Find(); err != nil {
		return "", ErrAppContainerUnsupported
	}
	namePtr, err := syscall.UTF16PtrFromString(strings.TrimSpace(name))
	if err != nil {
		return "", err
	}
	var sid *windowsSID
	hr, _, _ := procDeriveAppContainerSidFromAppContainerName.Call(uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&sid)))
	if int32(hr) < 0 {
		return "", fmt.Errorf("sandbox: DeriveAppContainerSid(%q): HRESULT 0x%08x", name, uint32(hr))
	}
	sidString, err := sidToString(sid)
	freeSID(sid)
	return sidString, err
}

// DeleteAppContainerProfile removes a profile created by CreateAppContainerProfile.
func DeleteAppContainerProfile(name string) error {
	if err := procDeleteAppContainerProfile.Find(); err != nil {
		return ErrAppContainerUnsupported
	}
	namePtr, err := syscall.UTF16PtrFromString(strings.TrimSpace(name))
	if err != nil {
		return err
	}
	hr, _, _ := procDeleteAppContainerProfile.Call(uintptr(unsafe.Pointer(namePtr)))
	if int32(hr) < 0 {
		return fmt.Errorf("sandbox: DeleteAppContainerProfile(%q): HRESULT 0x%08x", name, uint32(hr))
	}
	return nil
}

// pathGrantCache records paths already granted to a SID so a long-lived node does
// not re-run icacls over the worktree for every tool invocation.
var pathGrantCache sync.Map // key: sid|path|mode

// GrantAppContainerPathAccess grants an AppContainer SID read/execute (or modify) access to a
// directory tree. It shells out to the built-in icacls tool with separately-quoted arguments
// (never a shell), because building a merged DACL through SetNamedSecurityInfo would replace
// unrelated ACEs on the target.
func GrantAppContainerPathAccess(ctx context.Context, path, sid string, readOnly bool) error {
	args, err := BuildAppContainerGrantArgs(path, sid, readOnly)
	if err != nil {
		return err
	}
	mode := "modify"
	if readOnly {
		mode = "read"
	}
	key := strings.TrimSpace(sid) + "|" + args[0] + "|" + mode
	if _, ok := pathGrantCache.Load(key); ok {
		return nil
	}
	cmd := exec.CommandContext(ctx, "icacls", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox: icacls grant %s: %w (%s)", args[0], err, strings.TrimSpace(string(output)))
	}
	pathGrantCache.Store(key, struct{}{})
	return nil
}

func freeSID(sid *windowsSID) {
	if sid == nil {
		return
	}
	if err := procFreeSid.Find(); err != nil {
		return
	}
	_, _, _ = procFreeSid.Call(uintptr(unsafe.Pointer(sid)))
}

func sidToString(sid *windowsSID) (string, error) {
	if sid == nil {
		return "", errors.New("sandbox: nil SID")
	}
	if err := procConvertSidToStringSidW.Find(); err != nil {
		return "", fmt.Errorf("sandbox: ConvertSidToStringSidW unavailable: %w", err)
	}
	var str *uint16
	ok, _, callErr := procConvertSidToStringSidW.Call(uintptr(unsafe.Pointer(sid)), uintptr(unsafe.Pointer(&str)))
	if ok == 0 {
		return "", fmt.Errorf("sandbox: ConvertSidToStringSidW: %w", windowsCallError(callErr))
	}
	defer func() { _, _, _ = procLocalFree.Call(uintptr(unsafe.Pointer(str))) }()
	// SAFETY: ConvertSidToStringSidW returns a NUL-terminated UTF-16 string owned by LocalAlloc.
	return syscall.UTF16ToString(unsafe.Slice(str, 256)), nil
}

// probeAppContainerSupport creates and deletes a throwaway profile to prove the host can use
// AppContainer isolation. Any failure is treated as unavailable (fail closed).
func probeAppContainerSupport() bool {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return false
	}
	name := "agent-mesh-probe-" + hex.EncodeToString(suffix)
	if _, err := CreateAppContainerProfile(name, "agent-mesh probe", "capability probe"); err != nil {
		return false
	}
	_ = DeleteAppContainerProfile(name)
	return true
}
