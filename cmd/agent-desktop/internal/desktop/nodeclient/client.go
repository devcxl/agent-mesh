// Package nodeclient talks to the local agent-node service over a Unix domain
// socket (Linux, macOS) or a Windows named pipe.
//
// The service exposes GET /healthz (unauthenticated) and GET /v1/status
// (Bearer token from the node's 0600 token file). This client never executes
// shell commands and never talks to the filesystem beyond reading that token
// file.
package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrNoToken reports that the node token file is missing or unreadable.
var ErrNoToken = errors.New("nodeclient: node token unavailable")

// ErrOffline reports that the node service is not reachable.
var ErrOffline = errors.New("nodeclient: node service offline")

// Config configures the node client.
type Config struct {
	// SocketPath is the UDS path or named pipe name.
	SocketPath string
	// TokenFile is the agent-node local-service token file (mode 0600).
	TokenFile string
	// Timeout bounds each request. Default 2s: the service is local.
	Timeout time.Duration
	// HTTPClient overrides the transport; tests may inject it.
	HTTPClient *http.Client
}

// SessionStatus is one per-session worker entry of a resident daemon's
// /v1/status payload. Single-session nodes leave Sessions nil.
type SessionStatus struct {
	SessionID   string    `json:"session_id"`
	WorkspaceID string    `json:"workspace_id"`
	WorktreeID  string    `json:"worktree_id"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	StartedAt   time.Time `json:"started_at"`
	LastError   string    `json:"last_error,omitempty"`
}

// Status mirrors cmd/agent-node's StatusSnapshot. Fields the node cannot
// observe (for example a WireGuard handshake on a non-WireGuard node) stay
// empty and are rendered as unknown rather than guessed.
//
// A resident daemon additionally reports MaxSessions/ActiveSessions/Sessions.
// The daemon snapshot shares the identity fields with the single-session
// snapshot, so one shape decodes both.
type Status struct {
	NodeID          string    `json:"node_id,omitempty"`
	Version         string    `json:"version,omitempty"`
	Protocol        string    `json:"protocol,omitempty"`
	ProtocolVersion string    `json:"protocol_version,omitempty"`
	SessionID       string    `json:"session_id"`
	WorktreeID      string    `json:"worktree_id"`
	WorkspaceID     string    `json:"workspace_id"`
	LeaseOwnerID    string    `json:"lease_owner_id"`
	LeaseSessionID  string    `json:"lease_session_id,omitempty"`
	FencingToken    int64     `json:"fencing_token"`
	State           string    `json:"state"`
	StartedAt       time.Time `json:"started_at"`
	UptimeSeconds   int64     `json:"uptime_seconds,omitempty"`
	WGHandshakeAt   string    `json:"wg_handshake_at,omitempty"`
	LastError       string    `json:"last_error,omitempty"`

	// Daemon fields. MaxSessions is always present in a daemon snapshot and
	// absent from a single-session node, so it is the reliable discriminator.
	MaxSessions    int             `json:"max_sessions,omitempty"`
	ActiveSessions int             `json:"active_sessions,omitempty"`
	Sessions       []SessionStatus `json:"sessions,omitempty"`
}

// IsDaemon reports whether the status came from a resident daemon. A daemon
// always reports max_sessions, even when it has no workers.
func (s Status) IsDaemon() bool { return s.MaxSessions > 0 || s.Sessions != nil }

// ProtocolVersionString returns the node protocol, preferring the canonical
// "protocol" key and falling back to the legacy "protocol_version" key.
func (s Status) ProtocolVersionString() string {
	if s.Protocol != "" {
		return s.Protocol
	}
	return s.ProtocolVersion
}

// Health is the /healthz response.
type Health struct {
	Status string `json:"status"`
}

// Client is a local agent-node client. Its endpoint can be switched when the
// desktop changes the managed node between single-session and daemon mode.
type Client struct {
	mu          sync.RWMutex
	socket      string
	tokenFile   string
	http        *http.Client
	restoreHTTP *http.Client
	timeout     time.Duration
	customHTTP  bool
}

type endpointSnapshot struct {
	socket      string
	tokenFile   string
	http        *http.Client
	restoreHTTP *http.Client
}

// New validates cfg and builds a client.
func New(cfg Config) (*Client, error) {
	socket := strings.TrimSpace(cfg.SocketPath)
	if socket == "" {
		socket = DefaultSocketPath()
	}
	if socket == "" {
		return nil, errors.New("nodeclient: socket path is required")
	}
	hc := cfg.HTTPClient
	restoreHC := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 2 * time.Second
		}
		transport := newTransport(socket)
		hc = &http.Client{Timeout: timeout, Transport: transport}
		// Git restore can legitimately take longer than a status probe.
		restoreTimeout := timeout
		if restoreTimeout < 2*time.Minute {
			restoreTimeout = 2 * time.Minute
		}
		restoreHC = &http.Client{Timeout: restoreTimeout, Transport: newTransport(socket)}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Client{
		socket:      socket,
		tokenFile:   strings.TrimSpace(cfg.TokenFile),
		http:        hc,
		restoreHTTP: restoreHC,
		timeout:     timeout,
		customHTTP:  cfg.HTTPClient != nil,
	}, nil
}

// SocketPath is the configured local socket.
func (c *Client) SocketPath() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.socket
}

// SetEndpoint switches the local socket/token endpoint used by subsequent
// probes. Injected test HTTP clients keep their custom transport.
func (c *Client) SetEndpoint(socketPath, tokenFile string) error {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return errors.New("nodeclient: socket path is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.socket = socketPath
	c.tokenFile = strings.TrimSpace(tokenFile)
	if !c.customHTTP {
		timeout := c.timeout
		if timeout <= 0 {
			timeout = 2 * time.Second
		}
		c.http = &http.Client{Timeout: timeout, Transport: newTransport(socketPath)}
		restoreTimeout := timeout
		if restoreTimeout < 2*time.Minute {
			restoreTimeout = 2 * time.Minute
		}
		c.restoreHTTP = &http.Client{Timeout: restoreTimeout, Transport: newTransport(socketPath)}
	}
	return nil
}

func (c *Client) snapshot() endpointSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return endpointSnapshot{socket: c.socket, tokenFile: c.tokenFile, http: c.http, restoreHTTP: c.restoreHTTP}
}

// Health probes /healthz. It does not need the token.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var out Health
	if err := c.get(ctx, "/healthz", false, &out); err != nil {
		return Health{}, err
	}
	return out, nil
}

// Status reads /v1/status with the local-service Bearer token.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var out Status
	if err := c.get(ctx, "/v1/status", true, &out); err != nil {
		return Status{}, err
	}
	return out, nil
}

func (c *Client) get(ctx context.Context, path string, auth bool, out any) error {
	snap := c.snapshot()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent-node"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if auth {
		token, err := readTokenFile(snap.tokenFile)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := snap.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrOffline, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: node rejected the local token", ErrNoToken)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("nodeclient: GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("nodeclient: decode %s: %w", path, err)
	}
	return nil
}

// readToken reads the startup token file. On Unix it rejects files that other
// users could read or write, matching the 0600 contract of agent-node.
func (c *Client) readToken() (string, error) {
	return readTokenFile(c.snapshot().tokenFile)
}

func readTokenFile(tokenFile string) (string, error) {
	if strings.TrimSpace(tokenFile) == "" {
		return "", fmt.Errorf("%w: no token file configured", ErrNoToken)
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoToken, err)
	}
	if err := checkTokenMode(info.Mode()); err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoToken, err)
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoToken, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("%w: empty token file", ErrNoToken)
	}
	return token, nil
}
