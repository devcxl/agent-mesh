//go:build linux || darwin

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
)

func TestHealthAndStatusOverUnixSocket(t *testing.T) {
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
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"node_id":"node-1","version":"1.2.3","protocol":"v1","protocol_version":"v1","session_id":"s1","lease_session_id":"s1","state":"running","fencing_token":7,"uptime_seconds":42,"wg_handshake_at":"2026-12-09T10:00:00Z"}`))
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
	health, err := c.Health(ctx)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if health.Status != "ok" {
		t.Fatalf("health = %+v", health)
	}
	status, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.SessionID != "s1" || status.State != "running" || status.FencingToken != 7 {
		t.Fatalf("status = %+v", status)
	}
	if status.NodeID != "node-1" || status.Version != "1.2.3" {
		t.Fatalf("identity fields = %+v", status)
	}
	if status.ProtocolVersionString() != "v1" || status.LeaseSessionID != "s1" {
		t.Fatalf("protocol/lease fields = %+v", status)
	}
	if status.UptimeSeconds != 42 || status.WGHandshakeAt != "2026-12-09T10:00:00Z" {
		t.Fatalf("supervision fields = %+v", status)
	}
}

func TestStatusDecodesDaemonFields(t *testing.T) {
	var st Status
	if err := json.Unmarshal([]byte(`{"state":"running","max_sessions":4,"active_sessions":1,"sessions":[{"session_id":"s1","workspace_id":"ws-1","worktree_id":"wt-1","kind":"task","state":"running","started_at":"2026-12-09T10:00:00Z","last_error":"boom"}]}`), &st); err != nil {
		t.Fatal(err)
	}
	if !st.IsDaemon() {
		t.Fatal("status with max_sessions must be a daemon snapshot")
	}
	if st.MaxSessions != 4 || st.ActiveSessions != 1 || len(st.Sessions) != 1 {
		t.Fatalf("daemon fields = %+v", st)
	}
	session := st.Sessions[0]
	if session.SessionID != "s1" || session.WorkspaceID != "ws-1" || session.WorktreeID != "wt-1" ||
		session.Kind != "task" || session.State != "running" || session.LastError != "boom" {
		t.Fatalf("session = %+v", session)
	}
	if session.StartedAt.IsZero() {
		t.Fatal("session started_at not decoded")
	}
}

func TestStatusSingleNodeIsNotDaemon(t *testing.T) {
	var st Status
	if err := json.Unmarshal([]byte(`{"state":"running","session_id":"s1"}`), &st); err != nil {
		t.Fatal(err)
	}
	if st.IsDaemon() {
		t.Fatalf("single-session status must not be a daemon: %+v", st)
	}
}

func TestStatusFallsBackToLegacyProtocolVersion(t *testing.T) {
	var st Status
	if err := json.Unmarshal([]byte(`{"protocol_version":"v2"}`), &st); err != nil {
		t.Fatal(err)
	}
	if got := st.ProtocolVersionString(); got != "v2" {
		t.Fatalf("protocol = %q, want v2", got)
	}
}

func TestTokenFileMustBe0600(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "local-service.token")
	if err := os.WriteFile(tokenPath, []byte("node-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{SocketPath: filepath.Join(dir, "missing.sock"), TokenFile: tokenPath})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Status(context.Background())
	if err == nil {
		t.Fatal("expected permission error")
	}
	if !errors.Is(err, ErrNoToken) {
		t.Fatalf("error = %v, want ErrNoToken", err)
	}
}

func TestMissingNodeIsOffline(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{SocketPath: filepath.Join(dir, "missing.sock")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = c.Health(ctx)
	if err == nil {
		t.Fatal("expected offline error")
	}
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("error = %v, want ErrOffline", err)
	}
}
