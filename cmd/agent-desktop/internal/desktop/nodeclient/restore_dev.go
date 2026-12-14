//go:build agentmesh_restore_dev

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
	"strings"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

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

func (c *Client) restoreHTTPClient() *http.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.restoreHTTP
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
