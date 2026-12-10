package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

const maxLineBytes = 8 * 1024 * 1024

type stdioConn struct {
	cmd   *exec.Cmd
	pc    *sandbox.ProcController
	stdin io.WriteCloser

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResponse

	closeOnce sync.Once
	waitOnce  sync.Once
	done      chan struct{}
	waitErr   error
}

func newStdioConn(_ context.Context, cfg ServerConfig, allowUnsandboxed bool) (rpcConn, error) {
	if cfg.DisableSandbox && !allowUnsandboxed {
		return nil, fmt.Errorf("mcp: server %q requests DisableSandbox but unsandboxed stdio is not allowed", cfg.Name)
	}
	sbCfg := sandbox.Config{
		WorktreeDir: cfg.WorktreeDir,
		Env:         cfg.Env,
		Timeout:     cfg.Timeout,
	}
	spec := sandbox.CommandSpec{
		Command: cfg.Command,
		Args:    append([]string(nil), cfg.Args...),
		Dir:     cfg.WorktreeDir,
		Env:     cfg.Env,
	}
	command, args, err := buildSandboxCommand(cfg, sbCfg, spec, allowUnsandboxed)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(command, args...)
	cmd.Dir = cfg.WorktreeDir
	// Never inherit os.Environ(); only the explicit sanitized allowlist.
	cmd.Env = sandbox.BuildSanitizedEnv(sbCfg, spec)
	pc := &sandbox.ProcController{}
	pc.Configure(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp: stdin pipe for %s: %w", cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp: stdout pipe for %s: %w", cfg.Name, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp: stderr pipe for %s: %w", cfg.Name, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp: start %s: %w", cfg.Name, err)
	}
	// On Windows the Job Object can only be assigned after Start; on Unix this is
	// a no-op because Configure already established the process group.
	pc.Attach(cmd)

	c := &stdioConn{
		cmd:     cmd,
		pc:      pc,
		stdin:   stdin,
		pending: make(map[string]chan rpcResponse),
		done:    make(chan struct{}),
	}
	go c.readLoop(stdout)
	go func() {
		_, _ = io.Copy(io.Discard, stderr)
	}()
	return c, nil
}

func (c *stdioConn) readLoop(r io.Reader) {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := readLimitedLine(reader)
		if len(line) > 0 {
			c.handleLine(line)
		}
		if err != nil {
			c.failAll(err)
			return
		}
	}
}

func readLimitedLine(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, err := r.ReadBytes('\n')
		if len(out)+len(chunk) > maxLineBytes {
			return nil, errors.New("mcp: json-rpc line exceeds 8MiB")
		}
		out = append(out, chunk...)
		if err != nil {
			return out, err
		}
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			return out, nil
		}
	}
}

func (c *stdioConn) handleLine(line []byte) {
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return
	}
	if resp.Method != "" {
		// Server-initiated request/notification. Notifications are ignored; requests
		// are rejected explicitly so the server does not hang.
		if len(resp.ID) > 0 && responseID(resp.ID) != "" && responseID(resp.ID) != "null" {
			reply := map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(resp.ID),
				"error": map[string]any{
					"code":    -32601,
					"message": "method not supported by agent-node MCP client",
				},
			}
			_ = c.writeJSON(reply)
		}
		return
	}
	id := responseID(resp.ID)
	c.pendingMu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	if ok {
		ch <- resp
	}
}

func (c *stdioConn) failAll(err error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[string]chan rpcResponse)
	c.pendingMu.Unlock()
	for _, ch := range pending {
		ch <- rpcResponse{Error: &rpcError{Code: -32000, Message: err.Error()}}
	}
}

func (c *stdioConn) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	key := formatID(id)
	ch := make(chan rpcResponse, 1)
	c.pendingMu.Lock()
	c.pending[key] = ch
	c.pendingMu.Unlock()

	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	if err := c.writeJSON(req); err != nil {
		c.dropPending(key)
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		if len(resp.Result) == 0 {
			return json.RawMessage("null"), nil
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.dropPending(key)
		// A stuck MCP call is not reusable; tear down the process tree.
		_ = c.Close()
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("mcp: stdio session closed")
	}
}

func (c *stdioConn) Notify(_ context.Context, method string, params any) error {
	return c.writeJSON(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *stdioConn) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.stdin.Write(data); err != nil {
		return fmt.Errorf("mcp: write json-rpc: %w", err)
	}
	return nil
}

func (c *stdioConn) dropPending(key string) {
	c.pendingMu.Lock()
	delete(c.pending, key)
	c.pendingMu.Unlock()
}

func (c *stdioConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		if c.pc != nil {
			_ = c.pc.KillTree(c.cmd)
		} else if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		c.waitOnce.Do(func() {
			c.waitErr = c.cmd.Wait()
		})
		if c.pc != nil {
			// Release the Windows Job Object only after Wait so descendants are
			// reaped by the kill-on-close handle rather than leaked.
			c.pc.Release()
		}
		if c.waitErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(c.waitErr, &exitErr) {
				err = c.waitErr
			}
		}
		c.failAll(errors.New("mcp: stdio session closed"))
	})
	return err
}
