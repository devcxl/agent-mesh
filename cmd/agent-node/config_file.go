package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// NodeConfigFile is the non-secret on-disk agent-node configuration written by
// `agent-node setup` and read by `agent-node --config`. Secrets (device session
// tokens, WireGuard private keys, passwords, enrollment tokens) are never part
// of this schema; they live in separate 0600 files referenced by path.
type NodeConfigFile struct {
	HubURL                  *string `json:"hub_url,omitempty"`
	PublicHubURL            *string `json:"public_hub_url,omitempty"`
	TokenFile               *string `json:"token_file,omitempty"`
	WorkspaceID             *string `json:"workspace_id,omitempty"`
	SessionID               *string `json:"session_id,omitempty"`
	WorktreeID              *string `json:"worktree_id,omitempty"`
	WorktreeDir             *string `json:"worktree_dir,omitempty"`
	NodeID                  *string `json:"node_id,omitempty"`
	DeviceID                *string `json:"device_id,omitempty"`
	Socket                  *string `json:"socket,omitempty"`
	StateDir                *string `json:"state_dir,omitempty"`
	ProtocolVersion         *string `json:"protocol_version,omitempty"`
	LeaseSeconds            *int32  `json:"lease_seconds,omitempty"`
	ExecutionTimeoutSeconds *int32  `json:"execution_timeout_seconds,omitempty"`
	ModelID                 *string `json:"model_id,omitempty"`
	SystemPrompt            *string `json:"system_prompt,omitempty"`
	MCPConfig               *string `json:"mcp_config,omitempty"`
	Follow                  *bool   `json:"follow,omitempty"`
	MaxTurns                *int    `json:"max_turns,omitempty"`
	Daemon                  *bool   `json:"daemon,omitempty"`
	MaxSessions             *int    `json:"max_sessions,omitempty"`

	WGEnabled        *bool   `json:"wg_enabled,omitempty"`
	WGPrivateKeyFile *string `json:"wg_private_key_file,omitempty"`
	WGHubPublicKey   *string `json:"wg_hub_public_key,omitempty"`
	WGHubEndpoint    *string `json:"wg_hub_endpoint,omitempty"`
	WGAssignedIP     *string `json:"wg_assigned_ip,omitempty"`
	WGMeshCIDR       *string `json:"wg_mesh_cidr,omitempty"`
	WGInterfaceName  *string `json:"wg_interface,omitempty"`

	FallbackURL               *string `json:"fallback_url,omitempty"`
	FallbackPath              *string `json:"fallback_path,omitempty"`
	FallbackAllowInsecureHTTP *bool   `json:"fallback_insecure_http,omitempty"`
	FallbackHandshakeTimeout  *string `json:"fallback_handshake_timeout,omitempty"`
	FallbackProbeInterval     *string `json:"fallback_probe_interval,omitempty"`
	FallbackRecoveryInterval  *string `json:"fallback_recovery_interval,omitempty"`
	FallbackFailoverThreshold *int    `json:"fallback_failover_threshold,omitempty"`

	A2AListen                  *string `json:"a2a_listen,omitempty"`
	A2ARoot                    *string `json:"a2a_root,omitempty"`
	A2ATicketEd25519PublicKeys *string `json:"a2a_ticket_ed25519_public_keys,omitempty"`
	A2ATicketEd25519PublicKey  *string `json:"a2a_ticket_ed25519_public_key,omitempty"`
	A2ATicketEd25519KeyID      *string `json:"a2a_ticket_ed25519_key_id,omitempty"`

	WindowsAppContainer         *string `json:"windows_appcontainer,omitempty"`
	WindowsAppContainerFallback *bool   `json:"windows_appcontainer_fallback,omitempty"`

	// Non-secret setup metadata used by status/doctor/systemd planning.
	TokenExpiresAt *string          `json:"token_expires_at,omitempty"`
	Worktrees      []ConfigWorktree `json:"worktrees,omitempty"`
}

// ConfigWorktree records a worktree registered by `agent-node setup` so doctor
// and status can inspect it without talking to the Hub. Runtime behavior never
// depends on this list.
type ConfigWorktree struct {
	ID            string `json:"id,omitempty"`
	Path          string `json:"path"`
	Name          string `json:"name,omitempty"`
	Branch        string `json:"branch,omitempty"`
	BaseBranch    string `json:"base_branch,omitempty"`
	BaseCommitSHA string `json:"base_commit_sha,omitempty"`
}

const nodeConfigEnv = "AGENT_MESH_NODE_CONFIG"

// DefaultNodeConfigPath returns os.UserConfigDir()/agent-mesh/node.json,
// falling back to ~/.config like the CLI when UserConfigDir is unavailable.
func DefaultNodeConfigPath() (string, error) {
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

// resolveNodeConfigPath resolves an explicit path, the config env override, or
// the default user config path. Returned paths are absolute so relative paths
// inside the config can always be resolved against the config directory.
func resolveNodeConfigPath(explicit string) (string, error) {
	raw := strings.TrimSpace(explicit)
	if raw == "" {
		if v := strings.TrimSpace(os.Getenv(nodeConfigEnv)); v != "" {
			raw = v
		}
	}
	if raw == "" {
		p, err := DefaultNodeConfigPath()
		if err != nil {
			return "", err
		}
		return filepath.Abs(p)
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve config path %q: %w", raw, err)
	}
	return abs, nil
}

// prescanConfigFlag finds --config/-config before the full flag parse so the
// file can supply defaults for the remaining flags. It returns the last value.
func prescanConfigFlag(args []string) (value string, present bool, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--config" || arg == "-config":
			if i+1 >= len(args) {
				return "", true, fmt.Errorf("flag needs an argument: %s", arg)
			}
			i++
			value = args[i]
			present = true
		case strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "-config="):
			_, v, _ := strings.Cut(arg, "=")
			value = v
			present = true
		}
	}
	return value, present, nil
}

// loadNodeConfigFile reads the config file if it exists. A missing file is not
// an error (callers decide whether an explicit --config must exist).
func loadNodeConfigFile(path string) (*NodeConfigFile, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg NodeConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, true, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &cfg, true, nil
}

func resolveRelativeConfigPath(baseDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(baseDir, p)
}

// applyNodeConfigFile merges non-secret file values onto cfg. Relative paths
// are resolved against the directory containing the config file.
func applyNodeConfigFile(cfg *Config, file *NodeConfigFile, baseDir string) {
	if file == nil {
		return
	}
	setStr := func(dst *string, src *string) {
		if src != nil {
			*dst = strings.TrimSpace(*src)
		}
	}
	setPath := func(dst *string, src *string) {
		if src != nil {
			*dst = resolveRelativeConfigPath(baseDir, *src)
		}
	}
	setBool := func(dst *bool, src *bool) {
		if src != nil {
			*dst = *src
		}
	}
	setInt := func(dst *int, src *int) {
		if src != nil {
			*dst = *src
		}
	}
	setInt32 := func(dst *int32, src *int32) {
		if src != nil {
			*dst = *src
		}
	}

	setStr(&cfg.HubURL, file.HubURL)
	if file.PublicHubURL != nil {
		cfg.PublicHubURL = strings.TrimSpace(*file.PublicHubURL)
	}
	setPath(&cfg.TokenFile, file.TokenFile)
	setStr(&cfg.Workspace, file.WorkspaceID)
	setStr(&cfg.SessionID, file.SessionID)
	setStr(&cfg.WorktreeID, file.WorktreeID)
	setPath(&cfg.WorktreeDir, file.WorktreeDir)
	setStr(&cfg.NodeID, file.NodeID)
	setStr(&cfg.DeviceID, file.DeviceID)
	setPath(&cfg.SocketPath, file.Socket)
	setPath(&cfg.StateDir, file.StateDir)
	setStr(&cfg.ProtocolVersion, file.ProtocolVersion)
	setInt32(&cfg.LeaseSeconds, file.LeaseSeconds)
	setInt32(&cfg.ExecutionTimeoutSeconds, file.ExecutionTimeoutSeconds)
	setStr(&cfg.ModelID, file.ModelID)
	if file.SystemPrompt != nil {
		cfg.SystemPrompt = *file.SystemPrompt
	}
	setPath(&cfg.MCPConfigPath, file.MCPConfig)
	setBool(&cfg.Follow, file.Follow)
	setInt(&cfg.MaxTurns, file.MaxTurns)
	setBool(&cfg.Daemon, file.Daemon)
	setInt(&cfg.MaxSessions, file.MaxSessions)

	setBool(&cfg.WGEnabled, file.WGEnabled)
	setPath(&cfg.WGPrivateKeyFile, file.WGPrivateKeyFile)
	setStr(&cfg.WGHubPublicKey, file.WGHubPublicKey)
	setStr(&cfg.WGHubEndpoint, file.WGHubEndpoint)
	setStr(&cfg.WGAssignedIP, file.WGAssignedIP)
	setStr(&cfg.WGMeshCIDR, file.WGMeshCIDR)
	setStr(&cfg.WGInterfaceName, file.WGInterfaceName)

	setStr(&cfg.FallbackURL, file.FallbackURL)
	setStr(&cfg.FallbackPath, file.FallbackPath)
	setBool(&cfg.FallbackAllowInsecureHTTP, file.FallbackAllowInsecureHTTP)
	if file.FallbackHandshakeTimeout != nil {
		if d, err := time.ParseDuration(strings.TrimSpace(*file.FallbackHandshakeTimeout)); err == nil && d > 0 {
			cfg.FallbackHandshakeTimeout = d
		}
	}
	if file.FallbackProbeInterval != nil {
		if d, err := time.ParseDuration(strings.TrimSpace(*file.FallbackProbeInterval)); err == nil && d > 0 {
			cfg.FallbackProbeInterval = d
		}
	}
	if file.FallbackRecoveryInterval != nil {
		if d, err := time.ParseDuration(strings.TrimSpace(*file.FallbackRecoveryInterval)); err == nil && d > 0 {
			cfg.FallbackRecoveryInterval = d
		}
	}
	setInt(&cfg.FallbackFailoverThreshold, file.FallbackFailoverThreshold)

	setStr(&cfg.A2AListen, file.A2AListen)
	setPath(&cfg.A2ARoot, file.A2ARoot)
	setStr(&cfg.A2ATicketEd25519PublicKeys, file.A2ATicketEd25519PublicKeys)
	setStr(&cfg.A2ATicketEd25519PublicKey, file.A2ATicketEd25519PublicKey)
	setStr(&cfg.A2ATicketEd25519KeyID, file.A2ATicketEd25519KeyID)

	if file.WindowsAppContainer != nil {
		cfg.windowsAppContainerRaw = strings.TrimSpace(*file.WindowsAppContainer)
	}
	setBool(&cfg.WindowsAppContainerFallback, file.WindowsAppContainerFallback)

	if file.TokenExpiresAt != nil {
		cfg.TokenExpiresAt = strings.TrimSpace(*file.TokenExpiresAt)
	}
	if file.Worktrees != nil {
		cfg.Worktrees = make([]ConfigWorktree, 0, len(file.Worktrees))
		for _, wt := range file.Worktrees {
			wt.Path = resolveRelativeConfigPath(baseDir, wt.Path)
			cfg.Worktrees = append(cfg.Worktrees, wt)
		}
	}
}

// saveNodeConfigFile writes the non-secret config atomically with mode 0600.
func saveNodeConfigFile(path string, cfg *NodeConfigFile) error {
	if cfg == nil {
		return errors.New("agent-node: nil config")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return writeFileAtomic(path, append(data, '\n'), 0o600)
}

// writeFileAtomic writes data to a temp file in the destination directory,
// fsyncs it, forces mode, and renames it into place so a crash never leaves a
// truncated JSON/secret file.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp file for %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp file for %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp file for %s: %w", path, err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
