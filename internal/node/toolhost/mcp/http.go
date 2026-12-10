package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	mcpSessionHeader = "Mcp-Session-Id"
	maxHTTPBody      = 8 * 1024 * 1024
	maxHTTPErrBody   = 64 * 1024
)

type ipLookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

type httpConn struct {
	cfg       ServerConfig
	client    *http.Client
	transport *http.Transport
	url       string

	mu        sync.Mutex
	sessionID string
	nextID    atomic.Int64
}

// newHTTPConnWithOptions builds a hardened Streamable HTTP connection.
// lookup resolves hostnames for SSRF checks; allowLoopback is a test-only escape
// hatch that production callers cannot set.
func newHTTPConnWithOptions(cfg ServerConfig, lookup ipLookupFunc, allowLoopback bool) (rpcConn, error) {
	target, err := parseAndValidateHTTPURL(cfg.URL, lookup, allowLoopback)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	dialer := &net.Dialer{
		Timeout: timeout,
		// Control runs after DNS resolution and before connect, so a compromised
		// resolver (DNS rebinding) cannot steer the connection into loopback,
		// RFC1918, CGNAT, link-local metadata or the WireGuard 10.66.0.0/16 mesh.
		Control: func(_, address string, _ syscall.RawConn) error {
			if allowLoopback {
				return nil
			}
			ap, parseErr := netip.ParseAddrPort(address)
			if parseErr != nil {
				return fmt.Errorf("mcp: invalid dial address %q: %w", address, parseErr)
			}
			if sandbox.IsBlockedIP(ap.Addr()) {
				return fmt.Errorf("%w: dial blocked for internal IP %s", sandbox.ErrProxyBlocked, ap.Addr().Unmap())
			}
			return nil
		},
	}
	transport := &http.Transport{
		// Never inherit HTTP_PROXY/NO_PROXY from the host; the node process may be
		// pointed at the Hub or a local proxy that would bypass the dial checks.
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}
	return &httpConn{
		cfg:       cfg,
		transport: transport,
		url:       target.String(),
		client: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			// Zero trust: a redirect could re-target an internal IP that the
			// original URL validation never saw.
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("mcp: redirect to %s is not allowed", req.URL.Redacted())
			},
		},
	}, nil
}

// parseAndValidateHTTPURL enforces an http/https scheme and blocks loopback,
// private, link-local, CGNAT, metadata and WireGuard targets both by hostname and
// by resolved address. lookup == nil skips DNS validation (used at AddServer time);
// allowLoopback exists only so tests can target httptest servers.
func parseAndValidateHTTPURL(raw string, lookup ipLookupFunc, allowLoopback bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("mcp: empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("mcp: invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("mcp: unsupported URL scheme %q (want http or https)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("mcp: credentials in the MCP URL are not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("mcp: URL host is required")
	}
	if allowLoopback {
		return u, nil
	}
	if sandbox.IsBlockedHostname(host) {
		return nil, fmt.Errorf("%w: host %q is a loopback/internal name", sandbox.ErrProxyBlocked, host)
	}
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		if sandbox.IsBlockedIP(ip) {
			return nil, fmt.Errorf("%w: IP literal %s is internal", sandbox.ErrProxyBlocked, ip.Unmap())
		}
		return u, nil
	}
	if lookup == nil {
		return u, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("mcp: resolve %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("mcp: %q resolved to no addresses", host)
	}
	for _, ip := range ips {
		if sandbox.IsBlockedIP(ip) {
			return nil, fmt.Errorf("%w: host %q resolved to internal IP %s", sandbox.ErrProxyBlocked, host, ip.Unmap())
		}
	}
	return u, nil
}

func (c *httpConn) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxHTTPErrBody))
		// Upstream error bodies are untrusted and may echo request credentials; run
		// them through the shared redactor before they reach logs or Hub storage.
		snippet, _ := protocol.DefaultRedactor.RedactText(strings.TrimSpace(string(data)))
		return nil, fmt.Errorf("mcp: %s returned HTTP %d: %s", method, resp.StatusCode, snippet)
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
		return c.readSSEResponse(resp.Body, formatID(id))
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBody+1))
	if err != nil {
		return nil, fmt.Errorf("mcp: read %s response: %w", method, err)
	}
	if len(data) > maxHTTPBody {
		return nil, fmt.Errorf("mcp: %s response exceeds %d bytes", method, maxHTTPBody)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return json.RawMessage("null"), nil
	}
	var rpcResp rpcResponse
	if err := json.Unmarshal(data, &rpcResp); err != nil {
		return nil, fmt.Errorf("mcp: decode %s response: %w", method, err)
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	if len(rpcResp.Result) == 0 {
		return json.RawMessage("null"), nil
	}
	return rpcResp.Result, nil
}

func (c *httpConn) Notify(ctx context.Context, method string, params any) error {
	body, err := json.Marshal(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	resp, err := c.post(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHTTPErrBody))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("mcp: notification %s returned HTTP %d", method, resp.StatusCode)
	}
	return nil
}

func (c *httpConn) post(ctx context.Context, body []byte) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.cfg.Headers {
		httpReq.Header.Set(k, v)
	}
	c.mu.Lock()
	session := c.sessionID
	c.mu.Unlock()
	if session != "" {
		httpReq.Header.Set(mcpSessionHeader, session)
	}

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("mcp: http %s: %w", c.url, err)
	}
	if sid := resp.Header.Get(mcpSessionHeader); sid != "" {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}
	return resp, nil
}

// readSSEResponse scans a Streamable HTTP SSE body until the JSON-RPC response
// whose id matches wantID. Server notifications (notifications/progress, logging,
// etc.) carry no id and MUST be ignored rather than returned as the response; the
// old len(resp.ID) == 0 branch treated the first notification as the call result.
func (c *httpConn) readSSEResponse(r io.Reader, wantID string) (json.RawMessage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxHTTPBody)
	var data []byte
	dispatch := func(payload []byte) (json.RawMessage, bool, error) {
		if len(bytes.TrimSpace(payload)) == 0 {
			return nil, false, nil
		}
		var resp rpcResponse
		if err := json.Unmarshal(payload, &resp); err != nil {
			return nil, false, nil
		}
		id := responseID(resp.ID)
		if len(bytes.TrimSpace(resp.ID)) == 0 || id == "" || id == "null" {
			// Notification or unmatched response; keep reading.
			return nil, false, nil
		}
		if id != wantID {
			return nil, false, nil
		}
		if resp.Error != nil {
			return nil, true, resp.Error
		}
		if len(resp.Result) == 0 {
			return json.RawMessage("null"), true, nil
		}
		return resp.Result, true, nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(data) == 0 {
				continue
			}
			result, matched, err := dispatch(data)
			if err != nil {
				return nil, err
			}
			if matched {
				return result, nil
			}
			data = data[:0]
			continue
		}
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, payload...)
			if len(data) > maxHTTPBody {
				return nil, fmt.Errorf("mcp: sse event exceeds %d bytes", maxHTTPBody)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("mcp: sse event exceeds %d bytes", maxHTTPBody)
		}
		return nil, fmt.Errorf("mcp: read sse: %w", err)
	}
	if len(data) > 0 {
		result, matched, err := dispatch(data)
		if err != nil {
			return nil, err
		}
		if matched {
			return result, nil
		}
	}
	return nil, errors.New("mcp: sse stream ended without a matching response")
}

func (c *httpConn) Close() error {
	transport := c.transport
	if transport != nil {
		defer transport.CloseIdleConnections()
	}
	c.mu.Lock()
	session := c.sessionID
	c.sessionID = ""
	c.mu.Unlock()
	if session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set(mcpSessionHeader, session)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHTTPErrBody))
	return nil
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
