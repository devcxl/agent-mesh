package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// TransportStdio launches a per-worktree sandboxed subprocess speaking newline-delimited JSON-RPC.
	TransportStdio Transport = "stdio"
	// TransportHTTP uses MCP Streamable HTTP (single POST endpoint, JSON or SSE responses).
	TransportHTTP Transport = "streamable_http"

	defaultTimeout = 30 * time.Second
	clientName     = "agent-mesh-agent-node"
	clientVersion  = "0.1.0"
)

// Transport selects the MCP wire transport.
type Transport string

// ServerConfig configures one MCP server.
type ServerConfig struct {
	Name        string
	Transport   Transport
	Command     string
	Args        []string
	URL         string
	Headers     map[string]string
	Env         map[string]string
	WorktreeDir string
	Timeout     time.Duration
	// DisableSandbox is a test-only escape hatch. It is deliberately excluded
	// from JSON so an MCP catalog file cannot silently disable the OS sandbox,
	// and it is honoured only when HostConfig.AllowUnsandboxed is explicitly set
	// by the embedding process.
	DisableSandbox bool `json:"-"`
}

// HostConfig configures the MCP host.
type HostConfig struct {
	DefaultTimeout   time.Duration
	AllowUnsandboxed bool
	// Guard pins tool schema hashes across hosts/sessions. A daemon passes one
	// shared guard so per-work-item hosts still detect cross-turn mutations.
	// When nil NewHost creates an isolated guard.
	Guard *RugPullGuard
	// allowLoopbackHTTP is a test-only hook. Production callers cannot set it (it
	// is unexported), so HTTP MCP targets are always SSRF-checked in production.
	allowLoopbackHTTP bool
}

// Content is one MCP content item.
type Content struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Data     string          `json:"data,omitempty"`
	MIMEType string          `json:"mimeType,omitempty"`
	Raw      json.RawMessage `json:"-"`
}

// CallResult is a tool call result.
type CallResult struct {
	Content           []Content
	IsError           bool
	StructuredContent json.RawMessage
	// Truncated reports that at least one text item was cut to MaxTextBytes.
	Truncated bool
}

// Host owns MCP server sessions for all worktrees on this node.
type Host struct {
	cfg     HostConfig
	guard   *RugPullGuard
	mu      sync.Mutex
	servers map[string]*server
}

// NewHost constructs an MCP host.
func NewHost(cfg HostConfig) *Host {
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = defaultTimeout
	}
	if cfg.Guard == nil {
		cfg.Guard = NewRugPullGuard()
	}
	return &Host{
		cfg:     cfg,
		guard:   cfg.Guard,
		servers: make(map[string]*server),
	}
}

// AddServer registers a server configuration without starting it.
func (h *Host) AddServer(cfg ServerConfig) error {
	if strings.TrimSpace(cfg.Name) == "" {
		return errors.New("mcp: server name is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = h.cfg.DefaultTimeout
	}
	switch cfg.Transport {
	case TransportStdio:
		if strings.TrimSpace(cfg.Command) == "" {
			return fmt.Errorf("mcp: server %q stdio transport requires Command", cfg.Name)
		}
		if cfg.DisableSandbox && !h.cfg.AllowUnsandboxed {
			return fmt.Errorf("mcp: server %q requests DisableSandbox but unsandboxed stdio is not allowed (HostConfig.AllowUnsandboxed)", cfg.Name)
		}
	case TransportHTTP:
		if strings.TrimSpace(cfg.URL) == "" {
			return fmt.Errorf("mcp: server %q http transport requires URL", cfg.Name)
		}
		if _, err := parseAndValidateHTTPURL(cfg.URL, nil, h.cfg.allowLoopbackHTTP); err != nil {
			return fmt.Errorf("mcp: server %q: %w", cfg.Name, err)
		}
	default:
		return fmt.Errorf("mcp: server %q has unsupported transport %q", cfg.Name, cfg.Transport)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, exists := h.servers[cfg.Name]; exists {
		return fmt.Errorf("mcp: server %q already registered", cfg.Name)
	}
	h.servers[cfg.Name] = &server{cfg: cfg, host: h}
	return nil
}

// Start initializes one registered server.
func (h *Host) Start(ctx context.Context, name string) error {
	s, err := h.lookup(name)
	if err != nil {
		return err
	}
	return s.start(ctx)
}

// StartAll initializes every registered server.
func (h *Host) StartAll(ctx context.Context) error {
	h.mu.Lock()
	names := make([]string, 0, len(h.servers))
	for n := range h.servers {
		names = append(names, n)
	}
	h.mu.Unlock()
	sort.Strings(names)
	for _, name := range names {
		if err := h.Start(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// ListTools fetches tools/list, verifies the schema hash has not mutated, and
// returns the discovered tools.
func (h *Host) ListTools(ctx context.Context, name string) ([]Tool, error) {
	s, err := h.lookup(name)
	if err != nil {
		return nil, err
	}
	if err := s.start(ctx); err != nil {
		return nil, err
	}
	return s.listTools(ctx)
}

// CallTool invokes a tool after re-verifying the server's schema hash.
func (h *Host) CallTool(ctx context.Context, serverName, toolName string, args json.RawMessage) (CallResult, error) {
	return h.CallToolWithIdempotency(ctx, "", serverName, toolName, args)
}

// CallToolWithIdempotency invokes a tool and propagates a stable idempotency
// key to MCP servers via the protocol's _meta extension when non-empty. Servers
// that do not understand _meta ignore it; the node-side execution journal still
// guarantees at-most-once execution.
func (h *Host) CallToolWithIdempotency(ctx context.Context, idempotencyKey, serverName, toolName string, args json.RawMessage) (CallResult, error) {
	s, err := h.lookup(serverName)
	if err != nil {
		return CallResult{}, err
	}
	if err := s.start(ctx); err != nil {
		return CallResult{}, err
	}
	if _, err := s.listTools(ctx); err != nil {
		return CallResult{}, err
	}
	return s.callTool(ctx, toolName, args, idempotencyKey)
}

// Close terminates every server session and its process tree.
func (h *Host) Close() error {
	h.mu.Lock()
	servers := make([]*server, 0, len(h.servers))
	for _, s := range h.servers {
		servers = append(servers, s)
	}
	h.mu.Unlock()
	var errs []error
	for _, s := range servers {
		if err := s.close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (h *Host) lookup(name string) (*server, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.servers[name]
	if !ok {
		return nil, fmt.Errorf("mcp: server %q is not registered", name)
	}
	return s, nil
}

// server is one MCP session with cached init state.
type server struct {
	cfg  ServerConfig
	host *Host

	mu       sync.Mutex
	conn     rpcConn
	started  bool
	startErr error
	lastHash string
}

func (s *server) start(ctx context.Context) error {
	s.mu.Lock()
	if s.started && connIsBroken(s.conn) {
		// The read loop exited (or another goroutine tore down the wire) without
		// a caller observing the error yet. Drop the dead connection so this
		// call starts a fresh session instead of using a closed pipe forever.
		old := s.conn
		s.conn = nil
		s.started = false
		s.startErr = nil
		s.mu.Unlock()
		if old != nil {
			_ = old.Close()
		}
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	if s.started {
		return s.startErr
	}
	s.started = true

	callCtx, cancel := withTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	var conn rpcConn
	var err error
	switch s.cfg.Transport {
	case TransportStdio:
		conn, err = newStdioConn(callCtx, s.cfg, s.host.cfg.AllowUnsandboxed)
	case TransportHTTP:
		conn, err = newHTTPConnWithOptions(s.cfg, defaultLookupIP, s.host.cfg.allowLoopbackHTTP)
	default:
		err = fmt.Errorf("unsupported transport %q", s.cfg.Transport)
	}
	if err != nil {
		// Do not pin a permanent failure: a missing sandbox dependency or a
		// transient start error should be retried by the next call instead of
		// turning the server into a permanently broken session.
		s.started = false
		s.startErr = err
		return err
	}
	s.conn = conn

	params := map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    clientName,
			"version": clientVersion,
		},
	}
	if _, err := conn.Request(callCtx, "initialize", params); err != nil {
		_ = conn.Close()
		s.conn = nil
		s.started = false
		s.startErr = fmt.Errorf("mcp: initialize %s: %w", s.cfg.Name, err)
		return s.startErr
	}
	if err := conn.Notify(callCtx, "notifications/initialized", map[string]any{}); err != nil {
		_ = conn.Close()
		s.conn = nil
		s.started = false
		s.startErr = fmt.Errorf("mcp: initialized notification %s: %w", s.cfg.Name, err)
		return s.startErr
	}
	return nil
}

// markBroken drops the cached connection after a transport-level failure. A
// timed-out stdio call has already killed its process tree, so keeping started=true
// would make every later call fail with "session closed" forever.
func (s *server) markBroken(conn rpcConn) {
	s.mu.Lock()
	current := s.conn == conn
	if current {
		s.conn = nil
		s.started = false
		s.startErr = nil
	}
	s.mu.Unlock()
	if current {
		_ = conn.Close()
	}
}

func connIsBroken(conn rpcConn) bool {
	if conn == nil {
		return false
	}
	if b, ok := conn.(interface{ isBroken() bool }); ok {
		return b.isBroken()
	}
	return false
}

// isTransportFailure reports whether err came from the wire/process layer rather
// than a JSON-RPC error returned by a healthy server.
func isTransportFailure(err error) bool {
	var rpcErr *rpcError
	return !errors.As(err, &rpcErr)
}

func (s *server) listTools(ctx context.Context) ([]Tool, error) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return nil, fmt.Errorf("mcp: server %q is not started", s.cfg.Name)
	}
	callCtx, cancel := withTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	var (
		tools  []Tool
		cursor string
	)
	for page := 0; page < 32; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := conn.Request(callCtx, "tools/list", params)
		if err != nil {
			if isTransportFailure(err) {
				s.markBroken(conn)
			}
			return nil, fmt.Errorf("mcp: tools/list %s: %w", s.cfg.Name, err)
		}
		var result struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("mcp: decode tools/list %s: %w", s.cfg.Name, err)
		}
		tools = append(tools, result.Tools...)
		if result.NextCursor == "" {
			break
		}
		cursor = result.NextCursor
	}

	hash, err := s.host.guard.Verify(s.cfg.Name, tools)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.lastHash = hash
	s.mu.Unlock()
	return tools, nil
}

func (s *server) callTool(ctx context.Context, name string, args json.RawMessage, idempotencyKey string) (CallResult, error) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return CallResult{}, fmt.Errorf("mcp: server %q is not started", s.cfg.Name)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if !json.Valid(args) {
		return CallResult{}, errors.New("mcp: tool arguments must be valid JSON")
	}
	callCtx, cancel := withTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	params := map[string]any{
		"name":      name,
		"arguments": json.RawMessage(args),
	}
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		params["_meta"] = map[string]any{"agent_mesh/idempotency_key": key}
	}
	raw, err := conn.Request(callCtx, "tools/call", params)
	if err != nil {
		if isTransportFailure(err) {
			s.markBroken(conn)
		}
		return CallResult{}, fmt.Errorf("mcp: tools/call %s.%s: %w", s.cfg.Name, name, err)
	}
	var result struct {
		Content           []Content       `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return CallResult{}, fmt.Errorf("mcp: decode tools/call %s.%s: %w", s.cfg.Name, name, err)
	}
	content, truncated := sanitizeContent(result.Content)
	return CallResult{
		Content:           content,
		IsError:           result.IsError,
		StructuredContent: result.StructuredContent,
		Truncated:         truncated,
	}, nil
}

func (s *server) close() error {
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.started = false
	s.startErr = nil
	s.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		d = defaultTimeout
	}
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// rpcConn is the common JSON-RPC transport surface.
type rpcConn interface {
	Request(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
	Method  string          `json:"method,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

func responseID(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	s = strings.Trim(s, `"`)
	return s
}

func formatID(id int64) string { return strconv.FormatInt(id, 10) }
