package wgclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Control-plane tunnel protocol constants. The node client speaks RFC6455 to the Hub public
// plane and exchanges JSON envelopes inside binary frames.
const (
	TunnelDefaultPath       = "/v1/node/tunnel"
	TunnelDefaultMaxPayload = 4 << 20 // 4 MiB
	TunnelSubprotocol       = "agent-mesh.tunnel.v1"
	tunnelFrameLimit        = 256 // concurrent in-flight requests per connection
	wsAcceptGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// WebSocket opcodes (RFC 6455 §5.2).
const (
	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xA
)

// TunnelFrame is the JSON envelope carried inside binary WebSocket frames. Kind is one of
// "request", "response" or "error".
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

// TunnelTransportConfig configures the 443/TCP WSS fallback RoundTripper.
type TunnelTransportConfig struct {
	// BaseURL is the Hub public origin, e.g. https://hub.example.com.
	BaseURL string
	// Path is the tunnel endpoint path. Defaults to TunnelDefaultPath.
	Path string
	// Token is the Hub-signed Device JWT (enrollment session_token).
	Token string
	// WorkspaceID optionally pins the tunnel to a workspace.
	WorkspaceID string
	// TLSConfig overrides TLS settings for the tunnel connection.
	TLSConfig *tls.Config
	// AllowInsecureHTTP permits ws:// (plaintext) for httptest-based integration tests.
	AllowInsecureHTTP bool
	// MaxPayloadBytes caps a single request or response body. Defaults to 4 MiB.
	MaxPayloadBytes int64
	// HandshakeTimeout bounds TCP/TLS/WebSocket upgrade. Defaults to 10s.
	HandshakeTimeout time.Duration
	// RequestTimeout bounds a request when the context has no deadline. Defaults to 60s.
	RequestTimeout time.Duration
	// WriteTimeout bounds a single frame write. Defaults to 30s.
	WriteTimeout time.Duration
	// IdleTimeout bounds a read while no response is outstanding. Defaults to 90s; the Hub
	// pings every 15s so pongs keep the connection alive.
	IdleTimeout time.Duration
	// DialContext overrides the TCP dialer (tests and custom transports).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// Now is injectable for tests.
	Now func() time.Time
}

func (c TunnelTransportConfig) withDefaults() TunnelTransportConfig {
	if strings.TrimSpace(c.Path) == "" {
		c.Path = TunnelDefaultPath
	}
	if c.MaxPayloadBytes <= 0 {
		c.MaxPayloadBytes = TunnelDefaultMaxPayload
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = 10 * time.Second
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 60 * time.Second
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 30 * time.Second
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 90 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// TunnelTransport is an http.RoundTripper that carries Hub control-plane RPCs over a single
// WebSocket-style 443/TCP tunnel. It is the fallback data path when the WireGuard UDP plane is
// blocked by DPI or a firewall.
type TunnelTransport struct {
	cfg      TunnelTransportConfig
	endpoint *url.URL

	mu      sync.Mutex
	conn    *tunnelClientConn
	dialing *tunnelDialAttempt
	closed  bool
	nextID  atomic.Uint64
}

// tunnelDialAttempt represents a single in-progress connection dial shared by
// concurrent callers. Dialing happens without holding TunnelTransport.mu so
// Close and other callers are never blocked on TCP/TLS/WebSocket setup.
type tunnelDialAttempt struct {
	done   chan struct{}
	cancel context.CancelFunc
	conn   *tunnelClientConn
	err    error
}

var _ http.RoundTripper = (*TunnelTransport)(nil)

// NewTunnelTransport validates cfg and returns a lazy-connecting tunnel RoundTripper.
func NewTunnelTransport(cfg TunnelTransportConfig) (*TunnelTransport, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("wgclient: tunnel BaseURL is required")
	}
	endpoint, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil {
		return nil, fmt.Errorf("wgclient: parse tunnel BaseURL: %w", err)
	}
	switch endpoint.Scheme {
	case "https":
	case "http":
		if !cfg.AllowInsecureHTTP {
			return nil, errors.New("wgclient: plaintext tunnel requires AllowInsecureHTTP")
		}
	default:
		return nil, fmt.Errorf("wgclient: unsupported tunnel scheme %q", endpoint.Scheme)
	}
	if endpoint.Host == "" {
		return nil, errors.New("wgclient: tunnel BaseURL must include a host")
	}
	cfg = cfg.withDefaults()
	return &TunnelTransport{cfg: cfg, endpoint: endpoint}, nil
}

// CloseIdleConnections closes the underlying tunnel so the next request reconnects.
func (t *TunnelTransport) CloseIdleConnections() {
	t.mu.Lock()
	conn := t.conn
	t.conn = nil
	t.mu.Unlock()
	if conn != nil {
		conn.close()
	}
}

// Close permanently closes the transport.
func (t *TunnelTransport) Close() error {
	t.mu.Lock()
	t.closed = true
	conn := t.conn
	t.conn = nil
	attempt := t.dialing
	t.mu.Unlock()
	if attempt != nil {
		attempt.cancel()
	}
	if conn != nil {
		conn.close()
	}
	return nil
}

// RoundTrip implements http.RoundTripper.
func (t *TunnelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("wgclient: tunnel request is required")
	}
	// The request URL host is deliberately ignored: ConnectRPC clients are built against the
	// WireGuard-internal Hub URL, while the tunnel dials the public 443/TCP origin from config.
	// Only the method, path, headers and body cross the tunnel.
	ctx := req.Context()
	if isStreamingTunnelRequest(req) {
		// Bidirectional/server-streaming Connect RPCs must not be buffered: keep
		// the request body open and multiplex response chunks back as they arrive.
		return t.streamRoundTrip(ctx, req)
	}
	if _, ok := ctx.Deadline(); !ok && t.cfg.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.cfg.RequestTimeout)
		defer cancel()
	}

	var body []byte
	if req.Body != nil {
		defer req.Body.Close()
		limited := io.LimitReader(req.Body, t.cfg.MaxPayloadBytes+1)
		var err error
		body, err = io.ReadAll(limited)
		if err != nil {
			return nil, fmt.Errorf("wgclient: read tunnel request body: %w", err)
		}
		if int64(len(body)) > t.cfg.MaxPayloadBytes {
			return nil, fmt.Errorf("wgclient: tunnel request body exceeds %d bytes", t.cfg.MaxPayloadBytes)
		}
	}

	headers, err := tunnelHeaders(req.Header)
	if err != nil {
		return nil, err
	}
	frame := &TunnelFrame{
		Kind:    "request",
		ID:      t.frameID(),
		Method:  req.Method,
		Path:    req.URL.RequestURI(),
		Headers: headers,
		Body:    body,
	}

	conn, err := t.connection(ctx)
	if err != nil {
		return nil, err
	}
	respFrame, err := conn.roundTrip(ctx, frame)
	if err != nil {
		// A per-call deadline/cancellation only abandons this request; the WebSocket may still
		// be healthy for every other in-flight RPC. Only drop connections that the read loop or
		// a write failure has actually closed (protocol/transport errors).
		if conn.isClosed() {
			t.drop(conn)
		}
		return nil, err
	}
	if respFrame.Kind == "error" {
		return nil, fmt.Errorf("wgclient: tunnel error: %s", respFrame.Error)
	}
	if respFrame.Kind != "response" {
		return nil, fmt.Errorf("wgclient: unexpected tunnel frame kind %q", respFrame.Kind)
	}
	status := respFrame.Status
	if status <= 0 {
		status = http.StatusBadGateway
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header(respFrame.Headers),
		Body:          io.NopCloser(bytes.NewReader(respFrame.Body)),
		ContentLength: int64(len(respFrame.Body)),
		Request:       req,
	}, nil
}

func (t *TunnelTransport) frameID() string {
	return fmt.Sprintf("r%d-%d", t.nextID.Add(1), t.cfg.Now().UnixNano())
}

func (t *TunnelTransport) connection(ctx context.Context) (*tunnelClientConn, error) {
	for {
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return nil, errors.New("wgclient: tunnel transport closed")
		}
		if t.conn != nil && !t.conn.isClosed() {
			conn := t.conn
			t.mu.Unlock()
			return conn, nil
		}
		if attempt := t.dialing; attempt != nil {
			t.mu.Unlock()
			select {
			case <-attempt.done:
				if attempt.err != nil {
					return nil, attempt.err
				}
				if attempt.conn != nil && !attempt.conn.isClosed() {
					return attempt.conn, nil
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			t.mu.Unlock()
			return nil, err
		}
		dialCtx, cancel := context.WithCancel(context.Background())
		attempt := &tunnelDialAttempt{done: make(chan struct{}), cancel: cancel}
		t.dialing = attempt
		t.mu.Unlock()

		conn, err := t.dial(dialCtx)
		cancel()

		t.mu.Lock()
		if t.dialing == attempt {
			t.dialing = nil
		}
		if err == nil && t.closed {
			err = errors.New("wgclient: tunnel transport closed")
		}
		if err == nil {
			t.conn = conn
		}
		t.mu.Unlock()
		if err != nil && conn != nil {
			conn.close()
			conn = nil
		}
		attempt.conn = conn
		attempt.err = err
		close(attempt.done)
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
}

func (t *TunnelTransport) drop(target *tunnelClientConn) {
	t.mu.Lock()
	if t.conn == target {
		t.conn = nil
	}
	t.mu.Unlock()
	target.close()
}

func (t *TunnelTransport) dial(ctx context.Context) (*tunnelClientConn, error) {
	dial := t.cfg.DialContext
	if dial == nil {
		d := &net.Dialer{Timeout: t.cfg.HandshakeTimeout, KeepAlive: 25 * time.Second}
		dial = d.DialContext
	}
	addr := t.endpoint.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		defaultPort := "443"
		if t.endpoint.Scheme == "http" {
			defaultPort = "80"
		}
		addr = net.JoinHostPort(strings.Trim(addr, "[]"), defaultPort)
	}

	dialCtx, cancel := context.WithTimeout(ctx, t.cfg.HandshakeTimeout)
	defer cancel()
	raw, err := dial(dialCtx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("wgclient: dial tunnel %s: %w", addr, err)
	}

	if t.endpoint.Scheme == "https" {
		tlsCfg := t.cfg.TLSConfig
		if tlsCfg == nil {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			tlsCfg = tlsCfg.Clone()
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = t.endpoint.Hostname()
		}
		tlsConn := tls.Client(raw, tlsCfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("wgclient: tunnel TLS handshake: %w", err)
		}
		raw = tlsConn
	}

	conn, err := upgradeTunnel(ctx, raw, t.endpoint, t.cfg)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

func upgradeTunnel(
	ctx context.Context,
	conn net.Conn,
	endpoint *url.URL,
	cfg TunnelTransportConfig,
) (*tunnelClientConn, error) {
	deadline := time.Now().Add(cfg.HandshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, fmt.Errorf("wgclient: tunnel nonce: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	path := cfg.Path
	target := &url.URL{Path: path}
	if cfg.WorkspaceID != "" {
		query := url.Values{}
		query.Set("workspace_id", cfg.WorkspaceID)
		target.RawQuery = query.Encode()
	}

	var req bytes.Buffer
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", target.RequestURI())
	fmt.Fprintf(&req, "Host: %s\r\n", endpoint.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", key)
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Protocol: %s\r\n", TunnelSubprotocol)
	if cfg.Token != "" {
		fmt.Fprintf(&req, "Authorization: Bearer %s\r\n", cfg.Token)
	}
	if cfg.WorkspaceID != "" {
		fmt.Fprintf(&req, "X-Workspace-Id: %s\r\n", cfg.WorkspaceID)
	}
	req.WriteString("User-Agent: agent-mesh-node/1\r\n\r\n")
	if _, err := conn.Write(req.Bytes()); err != nil {
		return nil, fmt.Errorf("wgclient: tunnel upgrade write: %w", err)
	}

	br := bufio.NewReader(conn)
	status, headers, err := readTunnelHandshake(br)
	if err != nil {
		return nil, err
	}
	if status != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("wgclient: tunnel upgrade rejected with status %d", status)
	}
	wantAccept := computeWSAccept(key)
	if got := headers.Get("Sec-Websocket-Accept"); subtle.ConstantTimeCompare([]byte(got), []byte(wantAccept)) != 1 {
		return nil, errors.New("wgclient: invalid Sec-WebSocket-Accept")
	}
	if proto := headers.Get("Sec-Websocket-Protocol"); proto != "" && proto != TunnelSubprotocol {
		return nil, fmt.Errorf("wgclient: unsupported tunnel subprotocol %q", proto)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return newTunnelClientConn(conn, br, cfg), nil
}

func readTunnelHandshake(br *bufio.Reader) (int, textproto.MIMEHeader, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return 0, nil, fmt.Errorf("wgclient: read tunnel status line: %w", err)
	}
	parts := strings.SplitN(strings.TrimSpace(line), " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return 0, nil, fmt.Errorf("wgclient: malformed tunnel status line %q", strings.TrimSpace(line))
	}
	var status int
	if _, err := fmt.Sscanf(parts[1], "%d", &status); err != nil {
		return 0, nil, fmt.Errorf("wgclient: malformed tunnel status code %q", parts[1])
	}
	tp := textproto.NewReader(br)
	headers, err := tp.ReadMIMEHeader()
	if err != nil {
		return 0, nil, fmt.Errorf("wgclient: read tunnel headers: %w", err)
	}
	return status, headers, nil
}

func computeWSAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsAcceptGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Multiplexed stream frame kinds; mirrors internal/hub/gateway/wss_tunnel_stream.go.
const (
	tunnelKindStreamOpen    = "stream_open"
	tunnelKindStreamData    = "stream_data"
	tunnelKindStreamEnd     = "stream_end"
	tunnelKindStreamClose   = "stream_close"
	tunnelKindStreamHeaders = "stream_headers"
	tunnelKindStreamReset   = "stream_reset"
)

func isStreamingTunnelRequest(req *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	return strings.HasPrefix(ct, "application/connect+") || strings.HasPrefix(ct, "text/event-stream")
}

type clientTunnelStream struct {
	id     string
	conn   *tunnelClientConn
	events chan *TunnelFrame
	done   chan struct{}
	once   sync.Once
}

func newClientTunnelStream(conn *tunnelClientConn, id string) *clientTunnelStream {
	return &clientTunnelStream{
		id:     id,
		conn:   conn,
		events: make(chan *TunnelFrame, 64),
		done:   make(chan struct{}),
	}
}

func (st *clientTunnelStream) push(frame *TunnelFrame) {
	select {
	case st.events <- frame:
	case <-st.done:
	}
}

func (st *clientTunnelStream) close() {
	st.once.Do(func() { close(st.done) })
}

func (c *tunnelClientConn) registerStream(st *clientTunnelStream) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return c.closeErrLocked()
	}
	if len(c.streams) >= tunnelFrameLimit {
		return errors.New("wgclient: tunnel has too many open streams")
	}
	c.streams[st.id] = st
	return nil
}

func (c *tunnelClientConn) unregisterStream(id string) {
	c.mu.Lock()
	st := c.streams[id]
	delete(c.streams, id)
	c.mu.Unlock()
	if st != nil {
		st.close()
	}
}

func (c *tunnelClientConn) writeTunnelFrame(frame *TunnelFrame) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("wgclient: encode tunnel frame: %w", err)
	}
	return c.writeMessage(wsOpBinary, payload)
}

func (c *tunnelClientConn) closeErrLocked() error {
	if c.err != nil {
		return c.err
	}
	return io.ErrClosedPipe
}

func (t *TunnelTransport) streamRoundTrip(ctx context.Context, req *http.Request) (*http.Response, error) {
	headers, err := tunnelHeaders(req.Header)
	if err != nil {
		return nil, err
	}
	conn, err := t.connection(ctx)
	if err != nil {
		return nil, err
	}
	st := newClientTunnelStream(conn, t.frameID())
	if err := conn.registerStream(st); err != nil {
		return nil, err
	}
	open := &TunnelFrame{
		Kind:    tunnelKindStreamOpen,
		ID:      st.id,
		Method:  req.Method,
		Path:    req.URL.RequestURI(),
		Headers: headers,
	}
	if err := conn.writeTunnelFrame(open); err != nil {
		conn.unregisterStream(st.id)
		t.drop(conn)
		return nil, err
	}
	go st.pumpRequest(ctx, req.Body)

	contentType := strings.TrimSpace(req.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/connect+proto"
	}
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": []string{contentType}},
		Body:          &tunnelStreamBody{ctx: ctx, conn: conn, stream: st},
		ContentLength: -1,
		Request:       req,
	}, nil
}

func (st *clientTunnelStream) pumpRequest(ctx context.Context, body io.ReadCloser) {
	if body == nil {
		if err := ctx.Err(); err != nil {
			_ = st.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamReset, ID: st.id, Error: err.Error()})
			st.conn.unregisterStream(st.id)
			return
		}
		_ = st.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamEnd, ID: st.id})
		return
	}
	defer func() { _ = body.Close() }()
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = st.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamReset, ID: st.id, Error: err.Error()})
			st.conn.unregisterStream(st.id)
			return
		}
		n, readErr := body.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			if err := st.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamData, ID: st.id, Body: chunk}); err != nil {
				st.conn.unregisterStream(st.id)
				return
			}
		}
		if errors.Is(readErr, io.EOF) {
			_ = st.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamEnd, ID: st.id})
			return
		}
		if readErr != nil {
			_ = st.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamReset, ID: st.id, Error: readErr.Error()})
			return
		}
	}
}

type tunnelStreamBody struct {
	ctx    context.Context
	conn   *tunnelClientConn
	stream *clientTunnelStream

	mu     sync.Mutex
	buf    []byte
	closed bool
}

func (b *tunnelStreamBody) Read(p []byte) (int, error) {
	for len(b.buf) == 0 {
		select {
		case frame := <-b.stream.events:
			if frame == nil {
				return 0, io.EOF
			}
			switch frame.Kind {
			case tunnelKindStreamHeaders:
				continue
			case tunnelKindStreamData:
				b.buf = append(b.buf, frame.Body...)
			case tunnelKindStreamClose:
				b.conn.unregisterStream(b.stream.id)
				return 0, io.EOF
			case tunnelKindStreamReset:
				b.conn.unregisterStream(b.stream.id)
				if frame.Error == "" {
					frame.Error = "stream reset by hub"
				}
				return 0, fmt.Errorf("wgclient: tunnel stream reset: %s", frame.Error)
			case "error":
				b.conn.unregisterStream(b.stream.id)
				return 0, fmt.Errorf("wgclient: tunnel error: %s", frame.Error)
			default:
				continue
			}
		case <-b.stream.done:
			return 0, io.EOF
		case <-b.ctx.Done():
			_ = b.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamReset, ID: b.stream.id, Error: b.ctx.Err().Error()})
			b.conn.unregisterStream(b.stream.id)
			return 0, b.ctx.Err()
		case <-b.conn.done:
			return 0, b.conn.closeErr()
		}
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	return n, nil
}

func (b *tunnelStreamBody) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()
	_ = b.conn.writeTunnelFrame(&TunnelFrame{Kind: tunnelKindStreamReset, ID: b.stream.id, Error: "response body closed"})
	b.conn.unregisterStream(b.stream.id)
	return nil
}
