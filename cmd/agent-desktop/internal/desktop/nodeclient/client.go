// Package nodeclient talks to the local agent-node service over a Unix domain
// socket (Linux, macOS) or a Windows named pipe.
//
// The service exposes GET /healthz (unauthenticated) and GET /v1/status
// (Bearer token from the node's 0600 token file). This client never executes
// shell commands and never talks to the filesystem beyond reading that token
// file.
package nodeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// ErrNoToken reports that the node token file is missing or unreadable.
var ErrNoToken = errors.New("nodeclient: node token unavailable")

// ErrOffline reports that the node service is not reachable.
var ErrOffline = errors.New("nodeclient: node service offline")

// Worktree restore rejections mapped from the node's machine-readable codes.
var (
	ErrStaleFencing        = errors.New("nodeclient: stale fencing token")
	ErrFencingExpired      = errors.New("nodeclient: fencing token expired")
	ErrWrongWorktree       = errors.New("nodeclient: worktree not hosted by node")
	ErrIdempotencyConflict = errors.New("nodeclient: idempotency conflict")
	ErrRestoreFailed       = errors.New("nodeclient: worktree restore failed")
	ErrRestoreNotFound     = errors.New("nodeclient: restore record not found")
	ErrWorktreeBusy        = errors.New("nodeclient: worktree busy with an active turn")
	ErrStateDiverged       = errors.New("nodeclient: checkout diverged from restore target")
	ErrProtectedCollision  = errors.New("nodeclient: restore would overwrite excluded local content")
	ErrRecoveryRequired    = errors.New("nodeclient: interrupted restore requires recovery")
)

// RemoteError preserves the HTTP status and machine code from a local service
// rejection. Unwrap maps the node's code to a sentinel so callers can use
// errors.Is without string matching.
type RemoteError struct {
	Status  int
	Code    string
	Message string
}

func (e *RemoteError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("nodeclient: %s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("nodeclient: node returned HTTP %d: %s", e.Status, e.Message)
}

// Unwrap exposes the sentinel matching Code.
func (e *RemoteError) Unwrap() error {
	switch e.Code {
	case worktreerestore.CodeStaleFencing:
		return ErrStaleFencing
	case worktreerestore.CodeFencingExpired:
		return ErrFencingExpired
	case worktreerestore.CodeWrongWorktree:
		return ErrWrongWorktree
	case worktreerestore.CodeIdempotencyConflict:
		return ErrIdempotencyConflict
	case worktreerestore.CodeNotFound:
		return ErrRestoreNotFound
	case worktreerestore.CodeWorktreeBusy:
		return ErrWorktreeBusy
	case worktreerestore.CodeStateDiverged:
		return ErrStateDiverged
	case worktreerestore.CodeProtectedCollision:
		return ErrProtectedCollision
	case worktreerestore.CodeRecoveryRequired:
		return ErrRecoveryRequired
	case worktreerestore.CodeRestoreFailed, worktreerestore.CodeInvalidRequest, worktreerestore.CodePayloadTooLarge:
		return ErrRestoreFailed
	default:
		return nil
	}
}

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

func (c *Client) restoreHTTPClient() *http.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.restoreHTTP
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

// RestoreWorktree asks the local agent-node to restore its worktree to the
// checkpoint's Git tree/head. The node creates a safety snapshot first and
// returns stage awaiting_hub (disk restored, Hub branch pending) until
// CompleteWorktreeRestore is called. Replaying the same idempotency key
// returns the stored result without a second restore.
func (c *Client) RestoreWorktree(ctx context.Context, req worktreerestore.Request) (worktreerestore.Result, error) {
	var out worktreerestore.Result
	if err := c.doJSON(ctx, c.restoreHTTPClient(), http.MethodPost, "/v1/worktree/restore", req, &out); err != nil {
		return worktreerestore.Result{}, err
	}
	return out, nil
}

// CompleteWorktreeRestore marks the Hub conversation branch restored for an
// idempotency key already accepted by RestoreWorktree.
func (c *Client) CompleteWorktreeRestore(ctx context.Context, idempotencyKey string) (worktreerestore.Result, error) {
	var out worktreerestore.Result
	body := map[string]string{"idempotency_key": strings.TrimSpace(idempotencyKey)}
	if err := c.doJSON(ctx, c.restoreHTTPClient(), http.MethodPost, "/v1/worktree/restore/complete", body, &out); err != nil {
		return worktreerestore.Result{}, err
	}
	return out, nil
}

// WorktreeRestoreStatus reads the durable restore record for an idempotency
// key. It survives a node restart, so Desktop can inspect a pending partial
// restore without replaying it.
func (c *Client) WorktreeRestoreStatus(ctx context.Context, idempotencyKey string) (worktreerestore.Result, error) {
	var out worktreerestore.Result
	path := "/v1/worktree/restore?idempotency_key=" + url.QueryEscape(strings.TrimSpace(idempotencyKey))
	if err := c.doJSON(ctx, c.restoreHTTPClient(), http.MethodGet, path, nil, &out); err != nil {
		return worktreerestore.Result{}, err
	}
	return out, nil
}

func (c *Client) doJSON(ctx context.Context, hc *http.Client, method, path string, input, out any) error {
	snap := c.snapshot()
	if hc == nil {
		hc = snap.http
	}
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("nodeclient: encode %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent-node"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	token, err := readTokenFile(snap.tokenFile)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrOffline, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: node rejected the local token", ErrNoToken)
	}
	if resp.StatusCode != http.StatusOK {
		var remote worktreerestore.ErrorBody
		if json.Unmarshal(data, &remote) == nil && (remote.Code != "" || remote.Message != "") {
			return &RemoteError{Status: resp.StatusCode, Code: remote.Code, Message: remote.Message}
		}
		return &RemoteError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("nodeclient: decode %s %s: %w", method, path, err)
		}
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
