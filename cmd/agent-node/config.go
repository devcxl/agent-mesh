package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/a2a"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
	"github.com/devcxl/agent-mesh/internal/nodelocal"
)

// MCPConfig is the on-disk MCP server catalog.
type MCPConfig struct {
	Servers []mcp.ServerConfig `json:"servers"`
}

// Config is the agent-node runtime configuration. Secrets are sourced from
// flags/environment or separate 0600 files and are never written into config.
type Config struct {
	HubURL       string
	PublicHubURL string
	Token        string
	TokenFile    string
	Workspace    string
	SessionID    string
	WorktreeID   string
	WorktreeDir  string
	// NodeID is an optional stable node identity surfaced through /v1/status.
	// It is empty when the operator did not configure one.
	NodeID string
	// DeviceID is the optional device identity used for inbound A2A binding and
	// to namespace daemon-scoped state files when multiple devices share one
	// state directory. Empty keeps the legacy single-device paths.
	DeviceID string

	SocketPath string
	StateDir   string
	TokenPath  string

	// ConfigPath is the resolved (absolute) node JSON config path. A missing
	// default file is allowed; an explicitly requested missing file is an error.
	ConfigPath      string
	ConfigFileFound bool
	TokenExpiresAt  string
	Worktrees       []ConfigWorktree

	ProtocolVersion         string
	LeaseSeconds            int32
	ExecutionTimeoutSeconds int32
	ModelID                 string
	SystemPrompt            string
	MCPConfigPath           string

	// Follow keeps the process alive after a turn so a Hub-queued follow-up
	// (AppendUserMessage) can run on the same transcript. MaxTurns caps the
	// number of successful turns; 0 means unlimited.
	Follow   bool
	MaxTurns int

	// Daemon runs the resident multi-session worker: it long-polls
	// HubControlService.WaitForWork for queued sessions and pending follow-up
	// turns on this device, then claims, executes one turn, and parks each
	// session back in waiting_input. MaxSessions bounds concurrent workers.
	Daemon      bool
	MaxSessions int

	WGEnabled        bool
	WGPrivateKey     string
	WGPrivateKeyFile string
	WGHubPublicKey   string
	WGHubEndpoint    string
	WGAssignedIP     string
	WGMeshCIDR       string
	WGInterfaceName  string

	// Weak-network control-plane fallback over the Hub public 443/TCP WSS tunnel.
	FallbackURL               string
	FallbackPath              string
	FallbackAllowInsecureHTTP bool
	FallbackHandshakeTimeout  time.Duration
	FallbackProbeInterval     time.Duration
	FallbackRecoveryInterval  time.Duration
	FallbackFailoverThreshold int

	// Opt-in inbound A2A delegation endpoint (#21). Empty A2AListen disables it.
	// A2ATicketEd25519* configure EdDSA verification (preferred);
	// A2ATicketKey is the legacy HS256 shared key. A2ARoot is the node-local
	// root for bare repos/worktrees.
	A2AListen                  string
	A2ARoot                    string
	A2ATicketKey               string
	A2ATicketEd25519PublicKeys string
	A2ATicketEd25519PublicKey  string
	A2ATicketEd25519KeyID      string

	// WindowsAppContainer selects the Windows sandbox launch posture (#42):
	// auto (default) uses AppContainer when available, require refuses launch
	// without it, off keeps the legacy Job Object + approval behavior.
	WindowsAppContainer sandbox.AppContainerMode
	// WindowsAppContainerFallback permits non-high-risk tools to use the legacy
	// Job Object runner when AppContainer cannot be applied. Default false.
	WindowsAppContainerFallback bool

	// windowsAppContainerRaw carries the pre-parsed mode string through
	// config/env/flag precedence; LoadConfig parses it into WindowsAppContainer.
	windowsAppContainerRaw string
}

// LoadConfig parses flags, environment variables, and the optional node config
// file. Precedence is explicit CLI flag > environment variable > config file >
// built-in default. With no config file present, behavior is unchanged.
func LoadConfig(args []string, stderr io.Writer) (*Config, error) {
	explicitCfg, configFlagPresent, err := prescanConfigFlag(args)
	if err != nil {
		return nil, err
	}
	configPath, err := resolveNodeConfigPath(explicitCfg)
	if err != nil {
		return nil, err
	}
	envConfigExplicit := strings.TrimSpace(os.Getenv(nodeConfigEnv)) != ""
	explicitConfig := (configFlagPresent && strings.TrimSpace(explicitCfg) != "") || envConfigExplicit

	cfg := defaultConfig()
	fileCfg, found, err := loadNodeConfigFile(configPath)
	if err != nil {
		return nil, err
	}
	if explicitConfig && !found {
		return nil, fmt.Errorf("agent-node: config file not found: %s", configPath)
	}
	cfg.ConfigPath = configPath
	cfg.ConfigFileFound = found
	if found {
		applyNodeConfigFile(cfg, fileCfg, filepath.Dir(configPath))
	}
	envTokenSet, envWGPrivateKeySet := applyEnvOverrides(cfg)

	appContainerModeRaw := cfg.windowsAppContainerRaw
	if appContainerModeRaw == "" {
		appContainerModeRaw = string(sandbox.AppContainerAuto)
	}

	fs := flag.NewFlagSet("agent-node", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var configFlagValue = configPath
	fs.StringVar(&configFlagValue, "config", configPath, "Path to the non-secret node config JSON (default $XDG_CONFIG_HOME/agent-mesh/node.json)")
	fs.StringVar(&cfg.HubURL, "hub-url", cfg.HubURL, "Hub control-plane base URL (WireGuard internal plane)")
	fs.StringVar(&cfg.Token, "token", cfg.Token, "Device access token (Bearer); prefer AGENT_MESH_TOKEN or --token-file")
	fs.StringVar(&cfg.TokenFile, "token-file", cfg.TokenFile, "Read the device access token from a 0600 file")
	fs.StringVar(&cfg.Workspace, "workspace-id", cfg.Workspace, "Workspace UUID")
	fs.StringVar(&cfg.SessionID, "session-id", cfg.SessionID, "Session UUID to execute")
	fs.StringVar(&cfg.WorktreeID, "worktree-id", cfg.WorktreeID, "Worktree UUID")
	fs.StringVar(&cfg.WorktreeDir, "worktree-dir", cfg.WorktreeDir, "Local worktree directory")
	fs.StringVar(&cfg.NodeID, "node-id", cfg.NodeID, "Optional stable node identity reported by /v1/status")
	fs.StringVar(&cfg.DeviceID, "device-id", cfg.DeviceID, "Device identity used to namespace daemon state files when sharing a state directory")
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
	fs.BoolVar(&cfg.Follow, "follow", cfg.Follow, "Stay alive after a turn and run Hub-queued follow-up turns in the same session")
	fs.IntVar(&cfg.MaxTurns, "max-turns", cfg.MaxTurns, "Maximum successful turns in follow mode (0 = unlimited)")
	fs.BoolVar(&cfg.Daemon, "daemon", cfg.Daemon, "Run as a resident multi-session worker: discover queued sessions and pending follow-ups for this device")
	fs.IntVar(&cfg.MaxSessions, "max-sessions", cfg.MaxSessions, "Maximum concurrent sessions a daemon may execute (1-64, default 4)")
	fs.BoolVar(&cfg.WGEnabled, "wg-enabled", cfg.WGEnabled, "Route Hub RPCs through the userspace WireGuard dataplane")
	fs.StringVar(&cfg.WGPrivateKey, "wg-private-key", cfg.WGPrivateKey, "WireGuard private key (base64)")
	fs.StringVar(&cfg.WGPrivateKeyFile, "wg-private-key-file", cfg.WGPrivateKeyFile, "Read the WireGuard private key from a 0600 file")
	fs.StringVar(&cfg.WGHubPublicKey, "wg-hub-public-key", cfg.WGHubPublicKey, "Hub WireGuard public key (base64)")
	fs.StringVar(&cfg.WGHubEndpoint, "wg-hub-endpoint", cfg.WGHubEndpoint, "Hub WireGuard endpoint host:port")
	fs.StringVar(&cfg.WGAssignedIP, "wg-assigned-ip", cfg.WGAssignedIP, "Assigned mesh IPv4")
	fs.StringVar(&cfg.WGMeshCIDR, "wg-mesh-cidr", cfg.WGMeshCIDR, "Mesh CIDR")
	fs.StringVar(&cfg.WGInterfaceName, "wg-interface", cfg.WGInterfaceName, "WireGuard interface name")
	fs.StringVar(&cfg.FallbackURL, "fallback-url", cfg.FallbackURL, "Hub public origin for the 443/TCP WSS control-plane fallback (empty disables fallback)")
	fs.StringVar(&cfg.FallbackPath, "fallback-path", cfg.FallbackPath, "WSS tunnel endpoint path")
	fs.BoolVar(&cfg.FallbackAllowInsecureHTTP, "fallback-insecure-http", cfg.FallbackAllowInsecureHTTP, "Allow plaintext ws:// for the fallback tunnel (tests/dev only)")
	fs.DurationVar(&cfg.FallbackHandshakeTimeout, "fallback-handshake-timeout", cfg.FallbackHandshakeTimeout, "WireGuard handshake age after which the node fails over")
	fs.DurationVar(&cfg.FallbackProbeInterval, "fallback-probe-interval", cfg.FallbackProbeInterval, "Direct-plane health sampling interval")
	fs.DurationVar(&cfg.FallbackRecoveryInterval, "fallback-recovery-interval", cfg.FallbackRecoveryInterval, "Initial UDP recovery probe interval while in fallback")
	fs.IntVar(&cfg.FallbackFailoverThreshold, "fallback-failover-threshold", cfg.FallbackFailoverThreshold, "Consecutive unhealthy samples before failing over")
	fs.StringVar(&cfg.A2AListen, "a2a-listen", cfg.A2AListen, "Opt-in inbound A2A delegation listen address host:port (empty disables; WG plane only)")
	fs.StringVar(&cfg.A2ARoot, "a2a-root", cfg.A2ARoot, "Node-local root for A2A bare repos/worktrees (default: <state-dir>/a2a)")
	fs.StringVar(&cfg.A2ATicketEd25519PublicKeys, "a2a-ticket-ed25519-public-keys", cfg.A2ATicketEd25519PublicKeys, "Comma-separated kid=base64 Ed25519 public keys for Delegation Tickets")
	fs.StringVar(&cfg.A2ATicketEd25519PublicKey, "a2a-ticket-ed25519-public-key", cfg.A2ATicketEd25519PublicKey, "Single base64 Ed25519 public key for Delegation Tickets")
	fs.StringVar(&cfg.A2ATicketEd25519KeyID, "a2a-ticket-ed25519-key-id", cfg.A2ATicketEd25519KeyID, "Key id for --a2a-ticket-ed25519-public-key")
	fs.StringVar(&appContainerModeRaw, "windows-appcontainer", appContainerModeRaw, "Windows AppContainer launch posture: auto|require|off (default auto)")
	fs.BoolVar(&cfg.WindowsAppContainerFallback, "windows-appcontainer-fallback", cfg.WindowsAppContainerFallback, "Allow non-high-risk tools to fall back to the Job Object runner when AppContainer is unavailable")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("agent-node: unexpected arguments %v (run agent-node --help for usage)", fs.Args())
	}
	flagsSet := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { flagsSet[f.Name] = true })
	cfg.ConfigPath = configPath
	cfg.windowsAppContainerRaw = appContainerModeRaw
	cfg.LeaseSeconds = int32(leaseSeconds)
	cfg.ExecutionTimeoutSeconds = int32(executionSeconds)

	if flagsSet["config"] && configFlagValue != "" {
		// Keep ConfigPath aligned with the parsed flag value. prescan already
		// loaded this exact file for defaults.
		if abs, absErr := filepath.Abs(configFlagValue); absErr == nil {
			cfg.ConfigPath = abs
		} else {
			cfg.ConfigPath = configFlagValue
		}
	}
	if err := applyDerivedConfig(cfg, stderr); err != nil {
		return nil, err
	}

	// Device token precedence: explicit raw token/file flags > env raw token >
	// env/config token file. A secret is never read from the JSON config.
	readTokenFile := false
	switch {
	case flagsSet["token"] && strings.TrimSpace(cfg.Token) != "":
		cfg.Token = strings.TrimSpace(cfg.Token)
	case flagsSet["token-file"]:
		readTokenFile = true
		cfg.Token = ""
	case envTokenSet:
		cfg.Token = strings.TrimSpace(cfg.Token)
	default:
		readTokenFile = true
	}
	if readTokenFile && strings.TrimSpace(cfg.Token) == "" && strings.TrimSpace(cfg.TokenFile) != "" {
		data, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("agent-node: read token file: %w", err)
		}
		cfg.Token = strings.TrimSpace(string(data))
	}

	// WireGuard private key precedence mirrors the device token: explicit
	// raw/file flags > env raw > env/config file. Raw key material is never
	// stored in the JSON config.
	readWGKeyFile := false
	switch {
	case flagsSet["wg-private-key"] && strings.TrimSpace(cfg.WGPrivateKey) != "":
		cfg.WGPrivateKey = strings.TrimSpace(cfg.WGPrivateKey)
	case flagsSet["wg-private-key-file"]:
		readWGKeyFile = true
		cfg.WGPrivateKey = ""
	case envWGPrivateKeySet:
		cfg.WGPrivateKey = strings.TrimSpace(cfg.WGPrivateKey)
	default:
		readWGKeyFile = true
	}
	if readWGKeyFile && strings.TrimSpace(cfg.WGPrivateKey) == "" && strings.TrimSpace(cfg.WGPrivateKeyFile) != "" {
		data, err := os.ReadFile(cfg.WGPrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("agent-node: read wg private key file: %w", err)
		}
		cfg.WGPrivateKey = strings.TrimSpace(string(data))
	}
	return cfg, nil
}

// applyDerivedConfig validates the Windows AppContainer posture and computes
// derived paths shared by runtime loading and local status/doctor commands.
func applyDerivedConfig(cfg *Config, stderr io.Writer) error {
	raw := cfg.windowsAppContainerRaw
	if strings.TrimSpace(raw) == "" {
		raw = string(sandbox.AppContainerAuto)
	}
	mode, err := sandbox.ParseAppContainerMode(raw)
	if err != nil {
		return err
	}
	cfg.WindowsAppContainer = mode

	// Multiple agent-node processes (one per worktree) share the state dir. Scope
	// the default UDS/Named Pipe and local token by worktree id so a second node
	// cannot delete the first node's socket or overwrite its bearer token. An
	// explicit --socket / AGENT_MESH_NODE_SOCKET is respected as-is.
	//
	// A daemon hosts many worktrees, so it gets its own daemon-scoped socket and
	// token file instead of colliding with a manually started per-worktree node.
	// When a device identity is configured, the daemon files are additionally
	// namespaced by device so multiple devices can share one state directory.
	if cfg.SocketPath == defaultSocketPath() {
		scope := cfg.WorktreeID
		if cfg.Daemon {
			scope = nodelocal.DaemonScope(cfg.DeviceID)
		}
		cfg.SocketPath = worktreeScopedPath(cfg.SocketPath, scope)
	}
	cfg.HubURL = strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if cfg.Daemon {
		cfg.TokenPath = nodelocal.DaemonTokenPath(cfg.StateDir, cfg.DeviceID)
		if strings.TrimSpace(cfg.WorktreeID) != "" {
			if stderr != nil {
				fmt.Fprintf(stderr, "warning: --worktree-id is ignored in daemon mode; each work item supplies its own worktree\n")
			}
			cfg.WorktreeID = ""
		}
	} else {
		cfg.TokenPath = filepath.Join(cfg.StateDir, tokenFileName(cfg.WorktreeID))
	}
	if strings.TrimSpace(cfg.A2ARoot) == "" {
		cfg.A2ARoot = filepath.Join(cfg.StateDir, "a2a")
	}
	return nil
}

// defaultConfig builds built-in defaults before config file/env/flag overrides.
func defaultConfig() *Config {
	return &Config{
		HubURL:                    "",
		Token:                     "",
		TokenFile:                 "",
		Workspace:                 "",
		SessionID:                 "",
		WorktreeID:                "",
		WorktreeDir:               "",
		NodeID:                    "",
		DeviceID:                  "",
		SocketPath:                defaultSocketPath(),
		StateDir:                  defaultStateDir(),
		ProtocolVersion:           "v1",
		LeaseSeconds:              60,
		ExecutionTimeoutSeconds:   300,
		MaxSessions:               defaultMaxSessions,
		WGMeshCIDR:                "10.66.0.0/16",
		FallbackPath:              wgclient.TunnelDefaultPath,
		FallbackHandshakeTimeout:  30 * time.Second,
		FallbackProbeInterval:     5 * time.Second,
		FallbackRecoveryInterval:  30 * time.Second,
		FallbackFailoverThreshold: 2,
		windowsAppContainerRaw:    string(sandbox.AppContainerAuto),
	}
}

// applyEnvOverrides overlays environment variables onto cfg and reports
// whether the raw token and raw WireGuard key env vars were explicitly set
// (needed for token/key file precedence). Unparseable numeric/bool/duration
// env values preserve the config/default value, matching historical behavior.
func applyEnvOverrides(cfg *Config) (tokenSet, wgPrivateKeySet bool) {
	if v := envOr("AGENT_MESH_HUB_URL", ""); v != "" {
		cfg.HubURL = v
	}
	if v := envOr("AGENT_MESH_TOKEN", ""); v != "" {
		cfg.Token = v
		tokenSet = true
	}
	if v := envOr("AGENT_MESH_TOKEN_FILE", ""); v != "" {
		cfg.TokenFile = v
	}
	if v := envOr("AGENT_MESH_WORKSPACE_ID", ""); v != "" {
		cfg.Workspace = v
	}
	if v := envOr("AGENT_MESH_SESSION_ID", ""); v != "" {
		cfg.SessionID = v
	}
	if v := envOr("AGENT_MESH_WORKTREE_ID", ""); v != "" {
		cfg.WorktreeID = v
	}
	if v := envOr("AGENT_MESH_WORKTREE_DIR", ""); v != "" {
		cfg.WorktreeDir = v
	}
	if v := envOr("AGENT_MESH_NODE_ID", ""); v != "" {
		cfg.NodeID = v
	}
	if v := envOr("AGENT_MESH_DEVICE_ID", ""); v != "" {
		cfg.DeviceID = v
	}
	if v := envOr("AGENT_MESH_NODE_SOCKET", ""); v != "" {
		cfg.SocketPath = v
	}
	if v := envOr("AGENT_MESH_STATE_DIR", ""); v != "" {
		cfg.StateDir = v
	}
	if v := envOr("AGENT_MESH_PROTOCOL_VERSION", ""); v != "" {
		cfg.ProtocolVersion = v
	}
	if v := envOr("AGENT_MESH_MODEL_ID", ""); v != "" {
		cfg.ModelID = v
	}
	if v := envOr("AGENT_MESH_SYSTEM_PROMPT", ""); v != "" {
		cfg.SystemPrompt = v
	}
	if v := envOr("AGENT_MESH_MCP_CONFIG", ""); v != "" {
		cfg.MCPConfigPath = v
	}
	cfg.Follow = envBool("AGENT_MESH_FOLLOW", cfg.Follow)
	cfg.MaxTurns = envIntAllowZero("AGENT_MESH_MAX_TURNS", cfg.MaxTurns)
	cfg.Daemon = envBool("AGENT_MESH_DAEMON", cfg.Daemon)
	cfg.MaxSessions = envInt("AGENT_MESH_MAX_SESSIONS", cfg.MaxSessions)
	if v := envOr("AGENT_MESH_WG_PRIVATE_KEY", ""); v != "" {
		cfg.WGPrivateKey = v
		wgPrivateKeySet = true
	}
	if v := envOr("AGENT_MESH_WG_PRIVATE_KEY_FILE", ""); v != "" {
		cfg.WGPrivateKeyFile = v
	}
	if v := envOr("AGENT_MESH_WG_HUB_PUBLIC_KEY", ""); v != "" {
		cfg.WGHubPublicKey = v
	}
	if v := envOr("AGENT_MESH_WG_HUB_ENDPOINT", ""); v != "" {
		cfg.WGHubEndpoint = v
	}
	if v := envOr("AGENT_MESH_WG_ASSIGNED_IP", ""); v != "" {
		cfg.WGAssignedIP = v
	}
	if v := envOr("AGENT_MESH_WG_MESH_CIDR", ""); v != "" {
		cfg.WGMeshCIDR = v
	}
	if v := envOr("AGENT_MESH_WG_INTERFACE", ""); v != "" {
		cfg.WGInterfaceName = v
	}
	if v := envOr("AGENT_MESH_FALLBACK_URL", ""); v != "" {
		cfg.FallbackURL = v
	}
	if v := envOr("AGENT_MESH_FALLBACK_PATH", ""); v != "" {
		cfg.FallbackPath = v
	}
	cfg.FallbackAllowInsecureHTTP = envBool("AGENT_MESH_FALLBACK_INSECURE_HTTP", cfg.FallbackAllowInsecureHTTP)
	cfg.FallbackHandshakeTimeout = envDuration("AGENT_MESH_FALLBACK_HANDSHAKE_TIMEOUT", cfg.FallbackHandshakeTimeout)
	cfg.FallbackProbeInterval = envDuration("AGENT_MESH_FALLBACK_PROBE_INTERVAL", cfg.FallbackProbeInterval)
	cfg.FallbackRecoveryInterval = envDuration("AGENT_MESH_FALLBACK_RECOVERY_INTERVAL", cfg.FallbackRecoveryInterval)
	cfg.FallbackFailoverThreshold = envInt("AGENT_MESH_FALLBACK_FAILOVER_THRESHOLD", cfg.FallbackFailoverThreshold)
	if v := envOr("AGENT_MESH_A2A_LISTEN", ""); v != "" {
		cfg.A2AListen = v
	}
	if v := envOr("AGENT_MESH_A2A_ROOT", ""); v != "" {
		cfg.A2ARoot = v
	}
	if v := envOr("AGENT_MESH_A2A_TICKET_KEY", ""); v != "" {
		cfg.A2ATicketKey = v
	}
	if v := envOr("AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS", ""); v != "" {
		cfg.A2ATicketEd25519PublicKeys = v
	}
	if v := envOr("AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEY", ""); v != "" {
		cfg.A2ATicketEd25519PublicKey = v
	}
	if v := envOr("AGENT_MESH_A2A_TICKET_ED25519_KEY_ID", ""); v != "" {
		cfg.A2ATicketEd25519KeyID = v
	}
	cfg.WindowsAppContainerFallback = envBool("AGENT_MESH_WINDOWS_APPCONTAINER_FALLBACK", cfg.WindowsAppContainerFallback)
	if v := envOr("AGENT_MESH_WINDOWS_APPCONTAINER", ""); v != "" {
		cfg.windowsAppContainerRaw = v
	}
	return tokenSet, wgPrivateKeySet
}

// defaultMaxSessions bounds local daemon workers when --max-sessions is absent.
const defaultMaxSessions = 4

// maxSessionsCeiling caps local workers so one daemon cannot exhaust a host.
const maxSessionsCeiling = 64

// Validate enforces the minimum identity and filesystem requirements.
func (c *Config) Validate() error {
	switch {
	case c.HubURL == "":
		return errors.New("agent-node: --hub-url or AGENT_MESH_HUB_URL is required")
	case c.Token == "":
		return errors.New("agent-node: --token, --token-file, AGENT_MESH_TOKEN, or AGENT_MESH_TOKEN_FILE is required")
	}
	if c.Daemon {
		return c.validateDaemon()
	}
	switch {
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
	return c.validateLimits()
}

// validateDaemon enforces the resident-worker contract: the process is not
// pinned to a session or worktree, so only device identity and the Hub URL are
// required. The work item supplies workspace, worktree, model and system prompt.
func (c *Config) validateDaemon() error {
	if c.SessionID != "" {
		return errors.New("agent-node: --daemon cannot be combined with --session-id; the daemon discovers its own sessions")
	}
	if c.Follow {
		return errors.New("agent-node: --daemon cannot be combined with --follow; the daemon runs one turn per work item and leaves the session in waiting_input")
	}
	if c.MaxSessions < 1 || c.MaxSessions > maxSessionsCeiling {
		return fmt.Errorf("agent-node: --max-sessions must be between 1 and %d", maxSessionsCeiling)
	}
	if c.Workspace != "" {
		if _, err := uuid.Parse(c.Workspace); err != nil {
			return fmt.Errorf("agent-node: invalid workspace id: %w", err)
		}
	}
	if c.WorktreeDir != "" {
		info, err := os.Stat(c.WorktreeDir)
		if err != nil {
			return fmt.Errorf("agent-node: worktree dir: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("agent-node: worktree dir %s is not a directory", c.WorktreeDir)
		}
	}
	// Inbound A2A delegation needs a single-session process, so the daemon
	// ignores --a2a-listen (it logs a warning at startup). Do not fail daemon
	// validation on key material for a listener that will not start.
	return c.validateRuntimeLimits()
}

// validateLimits covers the checks shared by one-shot/follow and daemon mode.
func (c *Config) validateLimits() error {
	if err := c.validateRuntimeLimits(); err != nil {
		return err
	}
	return c.validateA2A()
}

// validateRuntimeLimits covers the lease/execution bounds and fallback setup.
func (c *Config) validateRuntimeLimits() error {
	if c.LeaseSeconds < 1 || c.LeaseSeconds > 3600 {
		return errors.New("agent-node: lease seconds must be between 1 and 3600")
	}
	if c.ExecutionTimeoutSeconds < 30 || c.ExecutionTimeoutSeconds > 86400 {
		return errors.New("agent-node: execution timeout seconds must be between 30 and 86400")
	}
	if c.MaxTurns < 0 {
		return errors.New("agent-node: max turns must be >= 0")
	}
	return c.validateFallback()
}

// validateA2A enforces the opt-in contract: an empty listen address leaves the
// inbound A2A endpoint inert, and enabling it requires ticket verification
// material — Ed25519 public keys (preferred) or the legacy HS256 shared key.
func (c *Config) validateA2A() error {
	addr := strings.TrimSpace(c.A2AListen)
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || strings.TrimSpace(port) == "" || strings.TrimSpace(host) == "" {
		return fmt.Errorf("agent-node: a2a listen address must be host:port, got %q", addr)
	}
	_, edEnabled, err := c.a2aEd25519VerificationKeys()
	if err != nil {
		return err
	}
	if !edEnabled && len(c.A2ATicketKey) < minA2ATicketKeyLen {
		return fmt.Errorf("agent-node: A2A requires AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS (preferred) or AGENT_MESH_A2A_TICKET_KEY of at least %d bytes", minA2ATicketKeyLen)
	}
	return nil
}

// a2aEd25519VerificationKeys parses the configured Ed25519 verification keys.
// The multi-key rotation form takes precedence over the single-key form; setting
// both is ambiguous and fails closed. The bool reports whether Ed25519 is
// configured at all (false = fall back to the legacy HS256 key).
func (c *Config) a2aEd25519VerificationKeys() (map[string]ed25519.PublicKey, bool, error) {
	multi := strings.TrimSpace(c.A2ATicketEd25519PublicKeys)
	single := strings.TrimSpace(c.A2ATicketEd25519PublicKey)
	if multi != "" && single != "" {
		return nil, false, errors.New("agent-node: set only one of AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS or AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEY")
	}
	if multi != "" {
		keys, err := a2a.ParseEd25519PublicKeys(multi)
		if err != nil {
			return nil, false, fmt.Errorf("agent-node: AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS: %w", err)
		}
		return keys, true, nil
	}
	if single != "" {
		key, err := a2a.ParseEd25519PublicKey(single)
		if err != nil {
			return nil, false, fmt.Errorf("agent-node: AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEY: %w", err)
		}
		kid := strings.TrimSpace(c.A2ATicketEd25519KeyID)
		if kid == "" {
			kid = a2a.TicketEd25519DefaultKeyID
		}
		return map[string]ed25519.PublicKey{kid: key}, true, nil
	}
	return nil, false, nil
}

// minA2ATicketKeyLen mirrors the strength of the Hub JWT signing key: HS256 keys
// shorter than 128 bits are brute-forceable, and tickets authorize command
// execution on this node.
const minA2ATicketKeyLen = 16

func (c *Config) validateFallback() error {
	if c.FallbackURL == "" {
		return nil
	}
	parsed, err := url.Parse(c.FallbackURL)
	if err != nil {
		return fmt.Errorf("agent-node: invalid fallback url: %w", err)
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !c.FallbackAllowInsecureHTTP {
			return errors.New("agent-node: fallback url must use https (set --fallback-insecure-http only for tests)")
		}
	default:
		return fmt.Errorf("agent-node: unsupported fallback url scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return errors.New("agent-node: fallback url must include a host")
	}
	if !strings.HasPrefix(c.FallbackPath, "/") {
		return errors.New("agent-node: fallback path must start with /")
	}
	if c.FallbackHandshakeTimeout <= 0 || c.FallbackProbeInterval <= 0 || c.FallbackRecoveryInterval <= 0 {
		return errors.New("agent-node: fallback intervals must be positive")
	}
	if c.FallbackFailoverThreshold < 1 {
		return errors.New("agent-node: fallback failover threshold must be >= 1")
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

func envDuration(key string, fallback time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	return fallback
}

func envIntAllowZero(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			return parsed
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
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
	return c.LocalLockPath(c.WorktreeID)
}

// LocalLockPath returns the local PID/flock file for one worktree. A daemon
// worker uses this per work item so two workers never run in the same worktree,
// and a manually started node observes the same lock.
func (c *Config) LocalLockPath(worktreeID string) string {
	return filepath.Join(c.StateDir, "locks", worktreeID+".lock")
}

// DaemonLockPath returns the device-scoped daemon lock. It prevents two
// resident daemons from sharing one state dir/device identity while allowing
// distinct devices to share the state directory.
func (c *Config) DaemonLockPath() string {
	return nodelocal.DaemonLockPath(c.StateDir, c.DeviceID)
}

// worktreeScopedPath inserts a worktree id before the path's extension so
// concurrent worktrees get distinct sockets/pipes while keeping the platform
// convention (e.g. /run/user/1000/agent-node-<id>.sock, \\.\pipe\agent-node-<id>).
func worktreeScopedPath(base, worktreeID string) string {
	return nodelocal.ScopedSocketPath(base, worktreeID)
}

// tokenFileName scopes the local-service bearer token file by worktree id.
func tokenFileName(worktreeID string) string {
	id := strings.TrimSpace(worktreeID)
	if id == "" {
		return "local-service.token"
	}
	return "local-service-" + id + ".token"
}
