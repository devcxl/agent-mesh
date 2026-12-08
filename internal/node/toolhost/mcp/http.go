package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mcpSessionHeader = "Mcp-Session-Id"
	maxHTTPBody      = 8 * 1024 * 1024
)

type httpConn struct {
	cfg    ServerConfig
	client *http.Client
	url    string

	mu        sync.Mutex
	sessionID string
	nextID    atomic.Int64
}

func newHTTPConn(cfg ServerConfig) (rpcConn, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &httpConn{
		cfg:    cfg,
		client: &http.Client{Timeout: timeout},
		url:    cfg.URL,
	}, nil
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
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return nil, fmt.Errorf("mcp: %s returned HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
		return c.readSSEResponse(resp.Body, formatID(id))
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBody))
	if err != nil {
		return nil, fmt.Errorf("mcp: read %s response: %w", method, err)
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
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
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

func (c *httpConn) readSSEResponse(r io.Reader, wantID string) (json.RawMessage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxHTTPBody)
	var data []byte
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(data) == 0 {
				continue
			}
			var resp rpcResponse
			if err := json.Unmarshal(data, &resp); err == nil {
				if resp.Error != nil {
					return nil, resp.Error
				}
				if len(resp.ID) == 0 || responseID(resp.ID) == wantID {
					if len(resp.Result) == 0 {
						return json.RawMessage("null"), nil
					}
					return resp.Result, nil
				}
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
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("mcp: read sse: %w", err)
	}
	if len(data) > 0 {
		var resp rpcResponse
		if err := json.Unmarshal(data, &resp); err == nil {
			if resp.Error != nil {
				return nil, resp.Error
			}
			if len(resp.Result) > 0 {
				return resp.Result, nil
			}
		}
	}
	return nil, errors.New("mcp: sse stream ended without a matching response")
}

func (c *httpConn) Close() error {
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
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}
