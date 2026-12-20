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

var errSessionClosed = errors.New("mcp: stdio session closed")

type pendingResult struct {
	resp rpcResponse
	err  error
}

type stdioConn struct {
	cmd   *exec.Cmd
	pc    *sandbox.ProcController
	stdin io.WriteCloser

	// writeSem serializes writes while remaining selectable on context deadline
	// and connection shutdown. A plain mutex could not be abandoned when a pipe
	// write blocks.
	writeSem chan struct{}
	nextID   atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan pendingResult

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
		cmd:      cmd,
		pc:       pc,
		stdin:    stdin,
		writeSem: make(chan struct{}, 1),
		pending:  make(map[string]chan pendingResult),
		done:     make(chan struct{}),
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
			// Transport failures must not be surfaced as JSON-RPC business
			// errors: callers use the concrete error type to decide whether the
			// session needs to be torn down and marked broken.
			transportErr := fmt.Errorf("mcp: read stdio json-rpc: %w", err)
			c.failAll(transportErr)
			_ = c.Close()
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
			_ = c.writeJSON(context.Background(), reply)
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
		ch <- pendingResult{resp: resp}
	}
}

func (c *stdioConn) failAll(err error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[string]chan pendingResult)
	c.pendingMu.Unlock()
	for _, ch := range pending {
		ch <- pendingResult{err: err}
	}
}

func (c *stdioConn) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	key := formatID(id)
	ch := make(chan pendingResult, 1)
	c.pendingMu.Lock()
	c.pending[key] = ch
	c.pendingMu.Unlock()

	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	if err := c.writeJSON(ctx, req); err != nil {
		c.dropPending(key)
		return nil, err
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		resp := res.resp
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
		c.dropPending(key)
		return nil, errSessionClosed
	}
}

func (c *stdioConn) Notify(ctx context.Context, method string, params any) error {
	return c.writeJSON(ctx, rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *stdioConn) writeJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if ctx == nil {
		ctx = context.Background()
	}

	select {
	case <-c.done:
		return errSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return errSessionClosed
	}

	result := make(chan error, 1)
	go func() {
		defer func() { <-c.writeSem }()
		if _, err := c.stdin.Write(data); err != nil {
			result <- fmt.Errorf("mcp: write json-rpc: %w", err)
			return
		}
		result <- nil
	}()

	select {
	case err := <-result:
		if err != nil {
			// A broken pipe means the child is gone or no longer reading; close
			// the session so subsequent calls fail fast and can be restarted.
			_ = c.Close()
			return err
		}
		return nil
	case <-ctx.Done():
		// Unblock the blocked pipe write by closing stdin and killing the child.
		_ = c.Close()
		return ctx.Err()
	case <-c.done:
		return errSessionClosed
	}
}

func (c *stdioConn) isBroken() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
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
		c.failAll(errSessionClosed)
	})
	return err
}
