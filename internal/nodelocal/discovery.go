package nodelocal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// EnvNodeConfig overrides the non-secret node.json path for both agent-node and agent-desktop.
	EnvNodeConfig = "AGENT_MESH_NODE_CONFIG"
	// SystemConfigPath is the Linux systemd install path written by `agent-node setup --system`.
	SystemConfigPath = "/etc/agent-node/node.json"
	// ConfigSourceUser identifies $XDG_CONFIG_HOME/agent-mesh/node.json.
	ConfigSourceUser = "user"
	// ConfigSourceSystem identifies /etc/agent-node/node.json.
	ConfigSourceSystem = "system"
	// ConfigSourceEnv identifies an explicit AGENT_MESH_NODE_CONFIG path.
	ConfigSourceEnv = "env"
)

// DefaultUserConfigPath returns os.UserConfigDir()/agent-mesh/node.json,
// falling back to ~/.config/agent-mesh/node.json when UserConfigDir fails.
func DefaultUserConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			if err != nil {
				return "", fmt.Errorf("determine config dir: %w", err)
			}
			return "", fmt.Errorf("determine home dir: %w", herr)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "agent-mesh", "node.json"), nil
}

// NodeConfigSummary holds the non-secret metadata parsed from node.json.
// Secrets (token values, WG private keys) are never represented here.
type NodeConfigSummary struct {
	Path         string
	Source       string
	HubURL       string
	PublicHubURL string
	WorkspaceID  string
	DeviceID     string
	Socket       string
	StateDir     string
	TokenFile    string
	Daemon       bool
	MaxSessions  int
}

type nodeConfigDisk struct {
	HubURL       string `json:"hub_url"`
	PublicHubURL string `json:"public_hub_url"`
	WorkspaceID  string `json:"workspace_id"`
	DeviceID     string `json:"device_id"`
	Socket       string `json:"socket"`
	StateDir     string `json:"state_dir"`
	Daemon       *bool  `json:"daemon"`
	MaxSessions  *int   `json:"max_sessions"`
}

// DiscoverNodeConfig locates and parses the active non-secret node.json using
// the same search order as `agent-node`:
//  1. explicit path or AGENT_MESH_NODE_CONFIG (source "env")
//  2. $XDG_CONFIG_HOME/agent-mesh/node.json (source "user")
//  3. /etc/agent-node/node.json on Linux when readable (source "system")
func DiscoverNodeConfig(explicit string) (NodeConfigSummary, bool, error) {
	path, source, err := resolveDiscoveredPath(explicit)
	if err != nil || path == "" {
		return NodeConfigSummary{}, false, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return NodeConfigSummary{}, false, nil
		}
		return NodeConfigSummary{}, false, fmt.Errorf("read node config %s: %w", path, err)
	}
	var disk nodeConfigDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return NodeConfigSummary{Path: path, Source: source}, true, fmt.Errorf("parse node config %s: %w", path, err)
	}
	baseDir := filepath.Dir(path)
	out := NodeConfigSummary{
		Path:         path,
		Source:       source,
		HubURL:       strings.TrimSpace(disk.HubURL),
		PublicHubURL: strings.TrimSpace(disk.PublicHubURL),
		WorkspaceID:  strings.TrimSpace(disk.WorkspaceID),
		DeviceID:     strings.TrimSpace(disk.DeviceID),
		Socket:       resolveRelativePath(baseDir, disk.Socket),
		StateDir:     resolveRelativePath(baseDir, disk.StateDir),
		MaxSessions:  4,
	}
	if disk.Daemon != nil {
		out.Daemon = *disk.Daemon
	}
	if disk.MaxSessions != nil && *disk.MaxSessions > 0 {
		out.MaxSessions = *disk.MaxSessions
	}
	if out.StateDir != "" {
		if out.Daemon {
			out.TokenFile = DaemonTokenPath(out.StateDir, out.DeviceID)
		} else {
			out.TokenFile = filepath.Join(out.StateDir, TokenFileName(""))
		}
	}
	return out, true, nil
}

func resolveDiscoveredPath(explicit string) (string, string, error) {
	if raw := strings.TrimSpace(explicit); raw != "" {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", "", err
		}
		return abs, ConfigSourceEnv, nil
	}
	if env := strings.TrimSpace(os.Getenv(EnvNodeConfig)); env != "" {
		abs, err := filepath.Abs(env)
		if err != nil {
			return "", "", err
		}
		return abs, ConfigSourceEnv, nil
	}
	userPath, err := DefaultUserConfigPath()
	if err == nil {
		if abs, absErr := filepath.Abs(userPath); absErr == nil {
			userPath = abs
		}
		if _, statErr := os.Stat(userPath); statErr == nil {
			return userPath, ConfigSourceUser, nil
		}
	}
	if runtime.GOOS == "linux" {
		if _, statErr := os.Stat(SystemConfigPath); statErr == nil {
			return SystemConfigPath, ConfigSourceSystem, nil
		}
	}
	return "", "", nil
}

func resolveRelativePath(baseDir, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || filepath.IsAbs(trimmed) {
		return trimmed
	}
	return filepath.Clean(filepath.Join(baseDir, trimmed))
}
