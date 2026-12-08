//go:build windows

package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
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
)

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
		return nil, fmt.Errorf("sandbox: CreateAppContainerProfile(%q): HRESULT 0x%08x", name, uint32(hr))
	}
	sidString, err := sidToString(sid)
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
	_, _, _ = procLocalFree.Call(uintptr(unsafe.Pointer(sid)))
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

// GrantAppContainerPathAccess grants an AppContainer SID read/execute (or modify) access to a
// directory tree. It shells out to the built-in icacls tool with separately-quoted arguments
// (never a shell), because building a merged DACL through SetNamedSecurityInfo would replace
// unrelated ACEs on the target.
func GrantAppContainerPathAccess(ctx context.Context, path, sid string, readOnly bool) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("sandbox: resolve appcontainer path: %w", err)
	}
	if !isAppContainerSID(sid) {
		return fmt.Errorf("sandbox: %q is not an AppContainer SID", sid)
	}
	permissions := "(OI)(CI)(M)"
	if readOnly {
		permissions = "(OI)(CI)(RX)"
	}
	cmd := exec.CommandContext(ctx, "icacls", abs, "/grant", "*"+sid+":"+permissions)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox: icacls grant %s: %w (%s)", abs, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func isAppContainerSID(sid string) bool {
	// AppContainer capability SIDs are S-1-15-2-<authority>-<...>.
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sid)), "S-1-15-2-")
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
