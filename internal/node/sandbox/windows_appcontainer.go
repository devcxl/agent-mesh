//go:build windows

package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// appContainerProfilePrefix prefixes per-worktree AppContainer profile names.
// Each worktree gets its own capability SID so NTFS grants added for one
// worktree never leak into another.
const appContainerProfilePrefix = "agent-mesh-wt-"

// appContainerEntry tracks one per-worktree profile, its active users, and the
// path grants added for it so cleanup can revoke exactly what we added.
type appContainerEntry struct {
	profile *AppContainerProfile
	refs    int
	grants  map[string]struct{}
}

var appContainerProfiles struct {
	mu      sync.Mutex
	entries map[string]*appContainerEntry
}

func appContainerProfileName(key string) string {
	sum := sha256.Sum256([]byte(normalizeProfileKey(key)))
	return appContainerProfilePrefix + hex.EncodeToString(sum[:8])
}

func normalizeProfileKey(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return "default"
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		trimmed = abs
	}
	return strings.ToLower(filepath.Clean(trimmed))
}

// AcquireAppContainerProfile returns the per-worktree AppContainer profile,
// creating it on first use. Concurrent callers for the same worktree share one
// profile and one set of grants.
func AcquireAppContainerProfile(key string) (*AppContainerProfile, error) {
	name := appContainerProfileName(key)
	appContainerProfiles.mu.Lock()
	defer appContainerProfiles.mu.Unlock()
	if appContainerProfiles.entries == nil {
		appContainerProfiles.entries = make(map[string]*appContainerEntry)
	}
	if entry := appContainerProfiles.entries[name]; entry != nil {
		entry.refs++
		return entry.profile, nil
	}
	profile, err := CreateAppContainerProfile(
		name,
		"agent-mesh sandbox "+name,
		"Per-worktree tool sandbox for agent-mesh agent-node",
	)
	if err != nil {
		return nil, err
	}
	appContainerProfiles.entries[name] = &appContainerEntry{
		profile: profile,
		refs:    1,
		grants:  make(map[string]struct{}),
	}
	return profile, nil
}

// ReleaseAppContainerProfile drops one reference acquired by
// AcquireAppContainerProfile. Cleanup happens process-wide at shutdown so a
// busy worktree does not churn ACLs between invocations.
func ReleaseAppContainerProfile(profile *AppContainerProfile) {
	if profile == nil {
		return
	}
	appContainerProfiles.mu.Lock()
	defer appContainerProfiles.mu.Unlock()
	if entry := appContainerProfiles.entries[profile.Name]; entry != nil && entry.refs > 0 {
		entry.refs--
	}
}

func recordAppContainerGrant(sid, path string) {
	appContainerProfiles.mu.Lock()
	defer appContainerProfiles.mu.Unlock()
	for _, entry := range appContainerProfiles.entries {
		if strings.EqualFold(entry.profile.SID, sid) {
			entry.grants[path] = struct{}{}
			return
		}
	}
}

// CleanupAppContainerProfiles revokes every NTFS grant this process added and
// deletes the per-worktree profiles. It is called when the sandbox is disposed
// (Registry.Close) and is safe to call more than once.
func CleanupAppContainerProfiles() error {
	appContainerProfiles.mu.Lock()
	entries := appContainerProfiles.entries
	appContainerProfiles.entries = nil
	appContainerProfiles.mu.Unlock()

	var errs []error
	for _, entry := range entries {
		for path := range entry.grants {
			if err := revokeAppContainerPathAccess(context.Background(), path, entry.profile.SID); err != nil {
				errs = append(errs, err)
			}
			clearPathGrantCache(entry.profile.SID, path)
		}
		if err := DeleteAppContainerProfile(entry.profile.Name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
		recordAppContainerGrant(sid, args[0])
		return nil
	}
	cmd := exec.CommandContext(ctx, "icacls", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox: icacls grant %s: %w (%s)", args[0], err, strings.TrimSpace(string(output)))
	}
	pathGrantCache.Store(key, struct{}{})
	recordAppContainerGrant(sid, args[0])
	return nil
}

// revokeAppContainerPathAccess removes every ACE that grants the AppContainer SID
// access to the path tree. Missing paths are ignored because the worktree may
// already be gone when the node disposes its sandbox.
func revokeAppContainerPathAccess(ctx context.Context, path, sid string) error {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("sandbox: stat grant path %s: %w", path, err)
	}
	args := []string{path, "/remove", "*" + strings.TrimSpace(sid), "/T"}
	cmd := exec.CommandContext(ctx, "icacls", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox: icacls revoke %s: %w (%s)", path, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func clearPathGrantCache(sid, path string) {
	readKey := strings.TrimSpace(sid) + "|" + path + "|read"
	modifyKey := strings.TrimSpace(sid) + "|" + path + "|modify"
	pathGrantCache.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok && (k == readKey || k == modifyKey) {
			pathGrantCache.Delete(key)
		}
		return true
	})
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

// freeLocalSID releases a SID allocated by ConvertStringSidToSidW, which uses
// LocalAlloc. Freeing it with FreeSid corrupts the process heap.
func freeLocalSID(sid *windowsSID) {
	if sid == nil {
		return
	}
	if err := procLocalFree.Find(); err != nil {
		return
	}
	_, _, _ = procLocalFree.Call(uintptr(unsafe.Pointer(sid)))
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
