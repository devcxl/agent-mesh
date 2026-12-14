// Package nodelocal computes the local agent-node filesystem layout shared by
// cmd/agent-node and the desktop supervisor.
//
// A single device keeps the historical unscoped names (daemon.lock,
// local-service-daemon.token, agent-node-daemon.sock). When a device identity
// is supplied (AGENT_MESH_DEVICE_ID / --device-id), the daemon-scoped files
// are namespaced by that identity so multiple devices can safely share one
// state directory without overwriting or locking each other out.
package nodelocal

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// DeviceScope returns a filesystem-safe scope token for a device identifier.
// Empty input means "no device scope" and preserves legacy single-device
// paths. Identifiers that already contain only safe path characters are used
// verbatim; anything else is replaced by a deterministic short hash so two
// distinct ids cannot collide through sanitization.
func DeviceScope(deviceID string) string {
	id := strings.TrimSpace(deviceID)
	if id == "" {
		return ""
	}
	const maxLen = 80
	safe := len(id) <= maxLen
	if safe {
		for _, r := range id {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
				continue
			}
			safe = false
			break
		}
	}
	if safe {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h-" + hex.EncodeToString(sum[:8])
}

// DaemonScope returns the socket/token filename scope for a resident daemon:
// "daemon" for the legacy single-device layout, or "daemon-<device>" when a
// device identity is configured.
func DaemonScope(deviceID string) string {
	scope := DeviceScope(deviceID)
	if scope == "" {
		return "daemon"
	}
	return "daemon-" + scope
}

// TokenFileName returns the local-service bearer token filename for scope.
// Empty scope is the legacy single-session token name.
func TokenFileName(scope string) string {
	id := strings.TrimSpace(scope)
	if id == "" {
		return "local-service.token"
	}
	return "local-service-" + id + ".token"
}

// DaemonLockPath is the device-scoped daemon lock under stateDir/locks.
func DaemonLockPath(stateDir, deviceID string) string {
	name := "daemon.lock"
	if scope := DeviceScope(deviceID); scope != "" {
		name = "daemon-" + scope + ".lock"
	}
	return filepath.Join(stateDir, "locks", name)
}

// DaemonTokenPath is the daemon-scoped local-service token under stateDir.
func DaemonTokenPath(stateDir, deviceID string) string {
	return filepath.Join(stateDir, TokenFileName(DaemonScope(deviceID)))
}

// ScopedSocketPath inserts scope before the path's extension so concurrent
// worktrees/devices get distinct sockets/pipes while keeping the platform
// convention (e.g. /run/user/1000/agent-node-<scope>.sock,
// \\.\pipe\agent-node-<scope>).
func ScopedSocketPath(base, scope string) string {
	id := strings.TrimSpace(scope)
	if id == "" {
		return base
	}
	if ext := filepath.Ext(base); ext != "" {
		return strings.TrimSuffix(base, ext) + "-" + id + ext
	}
	return base + "-" + id
}

// DaemonSocketPath is the default daemon socket path for deviceID.
func DaemonSocketPath(base, deviceID string) string {
	return ScopedSocketPath(base, DaemonScope(deviceID))
}
