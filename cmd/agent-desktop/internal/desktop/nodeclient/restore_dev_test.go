//go:build (linux || darwin) && agentmesh_restore_dev

package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func TestWorktreeRestoreClientOverUnixSocket(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "local-service.token")
	if err := os.WriteFile(tokenPath, []byte("node-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "node.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var lastReq worktreerestore.Request
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/worktree/restore", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"idempotency_key":"key-1","stage":"awaiting_hub","disk_restored":true,"hub_pending":true}`))
		case http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&lastReq); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if lastReq.FencingToken == 99 {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"code":"stale_fencing_token","error":"current=5 requested=99"}`))
				return
			}
			_, _ = w.Write([]byte(`{"idempotency_key":"key-1","stage":"awaiting_hub","disk_restored":true,"hub_pending":true,"safety_snapshot":{"ref_name":"refs/agent-checkpoints/safety-1"}}`))
		}
	})
	mux.HandleFunc("/v1/worktree/restore/complete", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body struct {
			Key string `json:"idempotency_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Key != "key-1" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"idempotency_key":"key-1","stage":"done","disk_restored":true,"hub_completed":true}`))
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	c, err := New(Config{SocketPath: sock, TokenFile: tokenPath})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req := worktreerestore.Request{
		WorktreeID: "wt-1", SessionID: "s1", CheckpointID: "cp-1",
		TargetTreeSHA: "tree", TargetHeadSHA: "head", TargetBranchName: "main",
		FencingToken: 5, IdempotencyKey: "key-1",
	}
	res, err := c.RestoreWorktree(ctx, req)
	if err != nil {
		t.Fatalf("RestoreWorktree: %v", err)
	}
	if res.Stage != worktreerestore.StageAwaitingHub || !res.HubPending || !res.DiskRestored || res.SafetySnapshot == nil {
		t.Fatalf("restore result = %+v", res)
	}
	if lastReq.TargetTreeSHA != "tree" || lastReq.IdempotencyKey != "key-1" || lastReq.FencingToken != 5 {
		t.Fatalf("server saw request = %+v", lastReq)
	}
	status, err := c.WorktreeRestoreStatus(ctx, "key-1")
	if err != nil || status.Stage != worktreerestore.StageAwaitingHub || !status.HubPending {
		t.Fatalf("status = %+v err=%v", status, err)
	}
	done, err := c.CompleteWorktreeRestore(ctx, "key-1")
	if err != nil || done.Stage != worktreerestore.StageDone || !done.HubCompleted {
		t.Fatalf("complete = %+v err=%v", done, err)
	}
	stale := req
	stale.FencingToken = 99
	if _, err := c.RestoreWorktree(ctx, stale); !errors.Is(err, ErrStaleFencing) {
		t.Fatalf("stale error = %v, want ErrStaleFencing", err)
	}
}
