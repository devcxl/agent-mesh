package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
)

// MCPConfig is the on-disk MCP server catalog.
type MCPConfig struct {
	Servers []mcp.ServerConfig `json:"servers"`
}

// Config is the agent-node runtime configuration. Secrets are only sourced from
// flags/environment and are never written into deploy artifacts.
type Config struct {
	HubURL      string
	Token       string
	TokenFile   string
	Workspace   string
	SessionID   string
	WorktreeID  string
	WorktreeDir string

	SocketPath string
	StateDir   string
	TokenPath  string

	ProtocolVersion         string
	LeaseSeconds            int32
	ExecutionTimeoutSeconds int32
	ModelID                 string
	SystemPrompt            string
	MCPConfigPath           string

	WGEnabled       bool
	WGPrivateKey    string
	WGHubPublicKey  string
	WGHubEndpoint   string
	WGAssignedIP    string
	WGMeshCIDR      string
	WGInterfaceName string
}

// LoadConfig parses flags and environment variables.
func LoadConfig(args []string, stderr io.Writer) (*Config, error) {
	cfg := &Config{
		HubURL:                  envOr("AGENT_MESH_HUB_URL", ""),
		Token:                   envOr("AGENT_MESH_TOKEN", ""),
		TokenFile:               envOr("AGENT_MESH_TOKEN_FILE", ""),
		Workspace:               envOr("AGENT_MESH_WORKSPACE_ID", ""),
		SessionID:               envOr("AGENT_MESH_SESSION_ID", ""),
		WorktreeID:              envOr("AGENT_MESH_WORKTREE_ID", ""),
		WorktreeDir:             envOr("AGENT_MESH_WORKTREE_DIR", ""),
		SocketPath:              envOr("AGENT_MESH_NODE_SOCKET", defaultSocketPath()),
		StateDir:                envOr("AGENT_MESH_STATE_DIR", defaultStateDir()),
		ProtocolVersion:         envOr("AGENT_MESH_PROTOCOL_VERSION", "v1"),
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
		ModelID:                 envOr("AGENT_MESH_MODEL_ID", ""),
		SystemPrompt:            envOr("AGENT_MESH_SYSTEM_PROMPT", ""),
		MCPConfigPath:           envOr("AGENT_MESH_MCP_CONFIG", ""),
		WGEnabled:               false,
		WGPrivateKey:            envOr("AGENT_MESH_WG_PRIVATE_KEY", ""),
		WGHubPublicKey:          envOr("AGENT_MESH_WG_HUB_PUBLIC_KEY", ""),
		WGHubEndpoint:           envOr("AGENT_MESH_WG_HUB_ENDPOINT", ""),
		WGAssignedIP:            envOr("AGENT_MESH_WG_ASSIGNED_IP", ""),
		WGMeshCIDR:              envOr("AGENT_MESH_WG_MESH_CIDR", "10.66.0.0/16"),
		WGInterfaceName:         envOr("AGENT_MESH_WG_INTERFACE", ""),
	}

	fs := flag.NewFlagSet("agent-node", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.HubURL, "hub-url", cfg.HubURL, "Hub control-plane base URL (WireGuard internal plane)")
	fs.StringVar(&cfg.Token, "token", cfg.Token, "Device access token (Bearer); prefer AGENT_MESH_TOKEN")
	fs.StringVar(&cfg.TokenFile, "token-file", cfg.TokenFile, "Read the device access token from a 0600 file")
	fs.StringVar(&cfg.Workspace, "workspace-id", cfg.Workspace, "Workspace UUID")
	fs.StringVar(&cfg.SessionID, "session-id", cfg.SessionID, "Session UUID to execute")
	fs.StringVar(&cfg.WorktreeID, "worktree-id", cfg.WorktreeID, "Worktree UUID")
	fs.StringVar(&cfg.WorktreeDir, "worktree-dir", cfg.WorktreeDir, "Local worktree directory")
	fs.StringVar(&cfg.SocketPath, "socket", cfg.SocketPath, "Local UDS/Named Pipe path")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "Node state directory (locks, tokens)")
	fs.StringVar(&cfg.ProtocolVersion, "protocol-version", cfg.ProtocolVersion, "Reported node protocol version")
	leaseSeconds := int(cfg.LeaseSeconds)
	executionSeconds := int(cfg.ExecutionTimeoutSeconds)
	fs.IntVar(&leaseSeconds, "lease-seconds", leaseSeconds, "Worktree lease TTL seconds")
	fs.IntVar(&executionSeconds, "execution-timeout-seconds", executionSeconds, "Execution deadline seconds")
	fs.StringVar(&cfg.ModelID, "model-id", cfg.ModelID, "Model UUID or name for StreamChat")
	fs.StringVar(&cfg.SystemPrompt, "system-prompt", cfg.SystemPrompt, "System prompt")
	fs.StringVar(&cfg.MCPConfigPath, "mcp-config", cfg.MCPConfigPath, "JSON file with MCP server definitions")
	fs.BoolVar(&cfg.WGEnabled, "wg-enabled", cfg.WGEnabled, "Route Hub RPCs through the userspace WireGuard dataplane")
	fs.StringVar(&cfg.WGPrivateKey, "wg-private-key", cfg.WGPrivateKey, "WireGuard private key (base64)")
	fs.StringVar(&cfg.WGHubPublicKey, "wg-hub-public-key", cfg.WGHubPublicKey, "Hub WireGuard public key (base64)")
	fs.StringVar(&cfg.WGHubEndpoint, "wg-hub-endpoint", cfg.WGHubEndpoint, "Hub WireGuard endpoint host:port")
	fs.StringVar(&cfg.WGAssignedIP, "wg-assigned-ip", cfg.WGAssignedIP, "Assigned mesh IPv4")
	fs.StringVar(&cfg.WGMeshCIDR, "wg-mesh-cidr", cfg.WGMeshCIDR, "Mesh CIDR")
	fs.StringVar(&cfg.WGInterfaceName, "wg-interface", cfg.WGInterfaceName, "WireGuard interface name")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	cfg.LeaseSeconds = int32(leaseSeconds)
	cfg.ExecutionTimeoutSeconds = int32(executionSeconds)

	cfg.HubURL = strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	cfg.TokenPath = filepath.Join(cfg.StateDir, "local-service.token")
	if strings.TrimSpace(cfg.Token) == "" && strings.TrimSpace(cfg.TokenFile) != "" {
		data, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("agent-node: read token file: %w", err)
		}
		cfg.Token = strings.TrimSpace(string(data))
	}
	return cfg, nil
}

// Validate enforces the minimum identity and filesystem requirements.
func (c *Config) Validate() error {
	switch {
	case c.HubURL == "":
		return errors.New("agent-node: --hub-url or AGENT_MESH_HUB_URL is required")
	case c.Token == "":
		return errors.New("agent-node: --token or AGENT_MESH_TOKEN is required")
	case c.Workspace == "":
		return errors.New("agent-node: --workspace-id or AGENT_MESH_WORKSPACE_ID is required")
	case c.SessionID == "":
		return errors.New("agent-node: --session-id or AGENT_MESH_SESSION_ID is required")
	case c.WorktreeID == "":
		return errors.New("agent-node: --worktree-id or AGENT_MESH_WORKTREE_ID is required")
	case c.WorktreeDir == "":
		return errors.New("agent-node: --worktree-dir or AGENT_MESH_WORKTREE_DIR is required")
	}
	if _, err := uuid.Parse(c.Workspace); err != nil {
		return fmt.Errorf("agent-node: invalid workspace id: %w", err)
	}
	if _, err := uuid.Parse(c.SessionID); err != nil {
		return fmt.Errorf("agent-node: invalid session id: %w", err)
	}
	if _, err := uuid.Parse(c.WorktreeID); err != nil {
		return fmt.Errorf("agent-node: invalid worktree id: %w", err)
	}
	info, err := os.Stat(c.WorktreeDir)
	if err != nil {
		return fmt.Errorf("agent-node: worktree dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("agent-node: worktree dir %s is not a directory", c.WorktreeDir)
	}
	if c.LeaseSeconds < 1 || c.LeaseSeconds > 3600 {
		return errors.New("agent-node: lease seconds must be between 1 and 3600")
	}
	if c.ExecutionTimeoutSeconds < 30 || c.ExecutionTimeoutSeconds > 86400 {
		return errors.New("agent-node: execution timeout seconds must be between 30 and 86400")
	}
	return nil
}

// LoadMCPConfig reads the optional MCP catalog.
func (c *Config) LoadMCPConfig() (MCPConfig, error) {
	if strings.TrimSpace(c.MCPConfigPath) == "" {
		return MCPConfig{}, nil
	}
	data, err := os.ReadFile(c.MCPConfigPath)
	if err != nil {
		return MCPConfig{}, fmt.Errorf("agent-node: read mcp config: %w", err)
	}
	var cfg MCPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return MCPConfig{}, fmt.Errorf("agent-node: parse mcp config: %w", err)
	}
	for i := range cfg.Servers {
		if cfg.Servers[i].WorktreeDir == "" {
			cfg.Servers[i].WorktreeDir = c.WorktreeDir
		}
		if cfg.Servers[i].Transport == "" {
			switch {
			case cfg.Servers[i].Command != "":
				cfg.Servers[i].Transport = mcp.TransportStdio
			case cfg.Servers[i].URL != "":
				cfg.Servers[i].Transport = mcp.TransportHTTP
			}
		}
		if cfg.Servers[i].Name == "" {
			return MCPConfig{}, fmt.Errorf("agent-node: mcp server %d is missing name", i)
		}
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func defaultStateDir() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-node")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("agent-node-%d", os.Getuid()))
}

// EnsureDirs creates the state and lock directories with 0700 permissions.
func (c *Config) EnsureDirs() error {
	if err := os.MkdirAll(c.StateDir, 0o700); err != nil {
		return fmt.Errorf("agent-node: create state dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(c.StateDir, "locks"), 0o700); err != nil {
		return fmt.Errorf("agent-node: create lock dir: %w", err)
	}
	return nil
}

// LockPath returns the per-worktree local PID/flock file path.
func (c *Config) LockPath() string {
	return filepath.Join(c.StateDir, "locks", c.WorktreeID+".lock")
}
