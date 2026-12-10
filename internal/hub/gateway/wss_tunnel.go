package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

const (
	// TunnelPath is the public-plane endpoint of the 443/TCP WSS control-plane fallback.
	TunnelPath = "/v1/node/tunnel"
	// DefaultTunnelMaxPayloadBytes caps a single tunneled request or response body.
	DefaultTunnelMaxPayloadBytes int64 = 4 << 20
	// DefaultTunnelPingInterval is the server-side keepalive period.
	DefaultTunnelPingInterval = 15 * time.Second
	// DefaultTunnelIdleTimeout closes a tunnel that has not produced any frame (including pongs).
	DefaultTunnelIdleTimeout = 45 * time.Second
	// DefaultTunnelWriteTimeout bounds a single frame write.
	DefaultTunnelWriteTimeout = 15 * time.Second
	// DefaultTunnelAuthTimeout bounds Device JWT + DB validation.
	DefaultTunnelAuthTimeout = 5 * time.Second
	// DefaultTunnelMaxConcurrent bounds in-flight tunneled requests per connection.
	DefaultTunnelMaxConcurrent = 8
)

// TunnelFrame is the JSON envelope exchanged inside WebSocket binary frames.
type TunnelFrame struct {
	Kind    string              `json:"kind"`
	ID      string              `json:"id,omitempty"`
	Method  string              `json:"method,omitempty"`
	Path    string              `json:"path,omitempty"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    []byte              `json:"body,omitempty"`
	Status  int                 `json:"status,omitempty"`
	Error   string              `json:"error,omitempty"`
}

// TunnelConfig configures the public-plane WSS control-plane tunnel handler.
type TunnelConfig struct {
	// Backend serves tunneled requests. Normally the internal WireGuard-plane mux, so tunneled
	// RPCs observe identical handlers, interceptors and db.Scope semantics.
	Backend http.Handler
	// Authenticator validates the Device JWT and resolves workspace scope. Required.
	Authenticator TunnelAuthenticator
	// AllowedPathPrefixes limits which backend procedures a tunneled request may reach.
	AllowedPathPrefixes []string
	MaxPayloadBytes     int64
	PingInterval        time.Duration
	IdleTimeout         time.Duration
	WriteTimeout        time.Duration
	AuthTimeout         time.Duration
	MaxConcurrent       int
	Now                 func() time.Time
	Logger              *slog.Logger
}

// DefaultTunnelAllowedPrefixes are the node control-plane procedures reachable over the tunnel.
// They match the RPCs agent-node issues over the WireGuard plane.
var DefaultTunnelAllowedPrefixes = []string{
	"/hub.v1.HubControlService/",
	"/hub.v1.CheckpointService/",
	"/hub.v1.ApprovalService/",
	"/tool.v1.BuiltinToolService/",
}

func (c TunnelConfig) withDefaults() TunnelConfig {
	if c.MaxPayloadBytes <= 0 {
		c.MaxPayloadBytes = DefaultTunnelMaxPayloadBytes
	}
	if len(c.AllowedPathPrefixes) == 0 {
		c.AllowedPathPrefixes = append([]string(nil), DefaultTunnelAllowedPrefixes...)
	}
	if c.PingInterval <= 0 {
		c.PingInterval = DefaultTunnelPingInterval
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = DefaultTunnelIdleTimeout
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = DefaultTunnelWriteTimeout
	}
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = DefaultTunnelAuthTimeout
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = DefaultTunnelMaxConcurrent
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	return c
}

type tunnelHandler struct {
	cfg TunnelConfig

	mu       sync.Mutex
	sessions map[*tunnelSession]struct{}
	closed   bool
}

// NewTunnelHandler validates cfg and returns the WSS tunnel http.Handler.
func NewTunnelHandler(cfg TunnelConfig) (http.Handler, error) {
	if cfg.Backend == nil {
		return nil, errors.New("gateway: tunnel Backend is required")
	}
	if cfg.Authenticator == nil {
		return nil, errors.New("gateway: tunnel Authenticator is required")
	}
	return &tunnelHandler{cfg: cfg.withDefaults(), sessions: make(map[*tunnelSession]struct{})}, nil
}

// Close terminates every active tunnel session so a server shutdown also cancels
// in-flight streaming RPCs instead of leaking hijacked connections.
func (h *tunnelHandler) Close() error {
	h.mu.Lock()
	h.closed = true
	sessions := make([]*tunnelSession, 0, len(h.sessions))
	for sess := range h.sessions {
		sessions = append(sessions, sess)
	}
	h.mu.Unlock()
	for _, sess := range sessions {
		sess.close()
	}
	return nil
}

func (h *tunnelHandler) register(sess *tunnelSession) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.sessions[sess] = struct{}{}
	return true
}

func (h *tunnelHandler) unregister(sess *tunnelSession) {
	h.mu.Lock()
	delete(h.sessions, sess)
	h.mu.Unlock()
}

// ServeHTTP implements the WebSocket upgrade, Device JWT authentication and frame loop.
func (h *tunnelHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isWebSocketUpgrade(r) {
		w.Header().Set("Upgrade", "websocket")
		writeTunnelHTTPError(w, http.StatusUpgradeRequired, "failed_precondition", "websocket upgrade required")
		return
	}
	token := tunnelRequestToken(r)
	if token == "" {
		writeTunnelHTTPError(w, http.StatusUnauthorized, "unauthenticated", "device token is required")
		return
	}
	workspaceID, err := tunnelRequestWorkspace(r)
	if err != nil {
		writeTunnelHTTPError(w, http.StatusBadRequest, "invalid_argument", "invalid workspace_id")
		return
	}

	authCtx, cancel := context.WithTimeout(r.Context(), h.cfg.AuthTimeout)
	identity, authErr := h.cfg.Authenticator.AuthenticateTunnel(authCtx, TunnelAuthRequest{
		Token:       token,
		WorkspaceID: workspaceID,
		RemoteAddr:  r.RemoteAddr,
		UserAgent:   r.UserAgent(),
	})
	cancel()
	if authErr != nil {
		h.writeAuthFailure(w, authErr)
		return
	}
	if identity.DeviceID == uuid.Nil {
		writeTunnelHTTPError(w, http.StatusUnauthorized, "unauthenticated", "device identity is required")
		return
	}
	// Defence in depth: the resolved scope must agree with the requested workspace.
	if identity.Scope.WorkspaceID != nil && workspaceID != nil && *identity.Scope.WorkspaceID != *workspaceID {
		writeTunnelHTTPError(w, http.StatusForbidden, "permission_denied", "workspace_id does not match authenticated scope")
		return
	}

	ws, err := upgradeWebSocket(w, r, TunnelSubprotocolName, h.cfg.MaxPayloadBytes)
	if err != nil {
		var upgradeErr *wsUpgradeError
		if errors.As(err, &upgradeErr) {
			writeTunnelHTTPError(w, upgradeErr.status, "failed_precondition", upgradeErr.message)
			return
		}
		h.cfg.Logger.Warn("wss tunnel upgrade failed", "err", err)
		writeTunnelHTTPError(w, http.StatusInternalServerError, "internal", "tunnel upgrade failed")
		return
	}
	h.serve(r, ws, identity)
}

// TunnelSubprotocolName is the WebSocket subprotocol used by the node fallback transport.
const TunnelSubprotocolName = "agent-mesh.tunnel.v1"

func (h *tunnelHandler) serve(r *http.Request, ws *wsServerConn, identity TunnelIdentity) {
	sessionCtx, cancel := context.WithCancel(context.Background())
	sess := newTunnelSession(h, identity, r, ws, sessionCtx, cancel)
	if !h.register(sess) {
		cancel()
		_ = ws.Close(wsCloseGoingAway, "hub shutting down")
		return
	}
	defer h.unregister(sess)
	defer cancel()
	defer func() { _ = ws.conn.Close() }()

	pingDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(h.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				if err := ws.WriteControlDeadline(wsOpPing, []byte("hb"), h.cfg.Now().Add(h.cfg.WriteTimeout)); err != nil {
					return
				}
			}
		}
	}()
	defer close(pingDone)

	sem := make(chan struct{}, h.cfg.MaxConcurrent)
	var inflight sync.WaitGroup
	defer func() {
		cancel()
		inflight.Wait()
	}()

	for {
		_ = ws.SetReadDeadline(h.cfg.Now().Add(h.cfg.IdleTimeout))
		opcode, payload, err := ws.ReadMessage()
		if err != nil {
			return
		}
		switch opcode {
		case wsOpPing:
			_ = ws.WriteControlDeadline(wsOpPong, payload, h.cfg.Now().Add(h.cfg.WriteTimeout))
		case wsOpPong:
			continue
		case wsOpClose:
			_ = ws.WriteControlDeadline(wsOpClose, payload, h.cfg.Now().Add(h.cfg.WriteTimeout))
			return
		case wsOpBinary:
			if isStreamFrame(payload) {
				// Data frames must never block the read loop: ordering and
				// backpressure are handled per stream inside the session.
				sess.handleStreamFrame(payload)
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				_ = sess.writeFrame(errorFrame(frameIDOf(payload), http.StatusTooManyRequests, "too many concurrent tunnel requests"))
				continue
			}
			inflight.Add(1)
			go func(payload []byte) {
				defer inflight.Done()
				defer func() { <-sem }()
				frame, fatal := h.processFrame(sessionCtx, identity, r, payload)
				if fatal {
					_ = ws.Close(wsCloseProtocolError, "protocol error")
					cancel()
					return
				}
				if frame == nil {
					return
				}
				_ = sess.writeFrame(frame)
			}(payload)
		default:
			_ = ws.Close(wsCloseProtocolError, "unsupported frame type")
			return
		}
	}
}

// wsCloseGoingAway is RFC 6455 §7.4.1 "going away".
const wsCloseGoingAway uint16 = 1001

func frameIDOf(payload []byte) string {
	var probe struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(payload, &probe)
	return probe.ID
}

func isStreamFrame(payload []byte) bool {
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return false
	}
	switch probe.Kind {
	case tunnelKindStreamOpen, tunnelKindStreamData, tunnelKindStreamEnd, tunnelKindStreamReset:
		return true
	default:
		return false
	}
}

// processFrame executes one tunneled request against the backend handler. fatal=true means the
// connection must be closed (protocol violation).
func (h *tunnelHandler) processFrame(
	ctx context.Context,
	identity TunnelIdentity,
	remote *http.Request,
	payload []byte,
) (*TunnelFrame, bool) {
	if int64(len(payload)) > h.cfg.MaxPayloadBytes {
		return nil, true
	}
	var frame TunnelFrame
	if err := json.Unmarshal(payload, &frame); err != nil {
		return nil, true
	}
	if frame.Kind != "request" || strings.TrimSpace(frame.ID) == "" {
		return errorFrame(frame.ID, http.StatusBadRequest, "invalid tunnel frame"), false
	}
	path, rawQuery, err := TunnelRequestPath(frame.Path)
	if err != nil {
		return errorFrame(frame.ID, http.StatusBadRequest, err.Error()), false
	}
	if !h.pathAllowed(path) {
		return errorFrame(frame.ID, http.StatusForbidden, "procedure is not available over the wss tunnel"), false
	}
	if int64(len(frame.Body)) > h.cfg.MaxPayloadBytes {
		return errorFrame(frame.ID, http.StatusRequestEntityTooLarge, "request body exceeds tunnel limit"), false
	}
	if err := EvaluateTunnelAccess(identity.AccessMode, frame.Method, path); err != nil {
		var accessErr *TunnelAccessError
		if errors.As(err, &accessErr) {
			return errorFrame(frame.ID, accessErr.Status, accessErr.Reason), false
		}
		return errorFrame(frame.ID, http.StatusForbidden, "access denied"), false
	}
	headers := http.Header{}
	for key, values := range frame.Headers {
		if !validHeader(key, values) {
			return errorFrame(frame.ID, http.StatusBadRequest, "invalid request header"), false
		}
		headers[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	if hdrWS := strings.TrimSpace(headers.Get(auth.HeaderWorkspaceID)); hdrWS != "" {
		if identity.Scope.WorkspaceID == nil || !strings.EqualFold(hdrWS, identity.Scope.WorkspaceID.String()) {
			return errorFrame(frame.ID, http.StatusForbidden, "workspace_id does not match authenticated scope"), false
		}
	}
	if isStreamingContentType(headers.Get("Content-Type")) {
		return errorFrame(frame.ID, http.StatusBadRequest, "streaming RPCs must use stream_open frames"), false
	}
	// The tunnel has already authenticated the device. Strip the credentials the
	// node used to open the tunnel so the ConnectInterceptor cannot re-authenticate
	// by remote IP (which is the public peer address) or a user JWT.
	headers.Del(auth.HeaderAuthorization)
	headers.Del(auth.HeaderDeviceToken)

	principal := auth.Principal{
		DeviceID:         &identity.DeviceID,
		WorkspaceID:      identity.Scope.WorkspaceID,
		DeviceAccessMode: identity.AccessMode,
		IsDevice:         true,
	}
	reqCtx := auth.ContextWithPrincipal(ctx, principal)

	req := &http.Request{
		Method:        frame.Method,
		URL:           &url.URL{Path: path, RawQuery: rawQuery},
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        headers,
		Body:          io.NopCloser(bytes.NewReader(frame.Body)),
		ContentLength: int64(len(frame.Body)),
		Host:          "tunnel.agent-mesh.internal",
		RemoteAddr:    remote.RemoteAddr,
		RequestURI:    frame.Path,
	}
	req = req.WithContext(reqCtx)

	recorder := newTunnelResponseRecorder(h.cfg.MaxPayloadBytes)
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				h.cfg.Logger.Error("wss tunnel backend panic", "panic", fmt.Sprint(recovered), "path", path)
				recorder.reset(http.StatusInternalServerError)
			}
		}()
		h.cfg.Backend.ServeHTTP(recorder, req)
	}()
	if recorder.overflow {
		return errorFrame(frame.ID, http.StatusBadGateway, "response body exceeds tunnel limit"), false
	}
	status := recorder.status
	if status == 0 {
		status = http.StatusOK
	}
	return &TunnelFrame{
		Kind:    "response",
		ID:      frame.ID,
		Status:  status,
		Headers: filterTunnelHeaders(recorder.header),
		Body:    recorder.body.Bytes(),
	}, false
}

func (h *tunnelHandler) pathAllowed(path string) bool {
	for _, prefix := range h.cfg.AllowedPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func (h *tunnelHandler) writeAuthFailure(w http.ResponseWriter, err error) {
	var authErr *TunnelAuthError
	if errors.As(err, &authErr) {
		writeTunnelHTTPError(w, authErr.Status, authErr.Code, authErr.Message)
		return
	}
	h.cfg.Logger.Warn("wss tunnel authentication failed", "err", err)
	// Fail closed without leaking internal details.
	writeTunnelHTTPError(w, http.StatusUnauthorized, "unauthenticated", "device authentication failed")
}

func tunnelRequestToken(r *http.Request) string {
	if header := strings.TrimSpace(r.Header.Get(auth.HeaderAuthorization)); header != "" {
		if bearer, ok := strings.CutPrefix(header, "Bearer "); ok {
			if token := strings.TrimSpace(bearer); token != "" {
				return token
			}
		}
	}
	if token := strings.TrimSpace(r.Header.Get(auth.HeaderDeviceToken)); token != "" {
		return token
	}
	// `session_token` is the name used by JoinMesh and by the enrollment contract.
	return strings.TrimSpace(r.URL.Query().Get("session_token"))
}

func tunnelRequestWorkspace(r *http.Request) (*uuid.UUID, error) {
	raw := strings.TrimSpace(r.Header.Get(auth.HeaderWorkspaceID))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	}
	if raw == "" {
		return nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return nil, errors.New("gateway: invalid workspace id")
	}
	return &id, nil
}

func errorFrame(id string, status int, message string) *TunnelFrame {
	return &TunnelFrame{Kind: "error", ID: id, Status: status, Error: message}
}

func writeTunnelHTTPError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: message})
}
