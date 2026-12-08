//go:build linux || darwin

package nodeclient

import (
	"context"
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
		_, _ = w.Write([]byte(`{"session_id":"s1","state":"running","protocol_version":"v1","fencing_token":7}`))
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
