//go:build linux || darwin

package nodeclient

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func startLocalStatusServer(t *testing.T, dir, name, token, nodeID string) string {
	t.Helper()
	sock := filepath.Join(dir, name+".sock")
	tokenPath := filepath.Join(dir, name+".token")
	if err := os.WriteFile(tokenPath, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"node_id":"` + nodeID + `","state":"running","protocol":"v1"}`))
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return sock
}

func TestSetEndpointSwitchesSocketAndToken(t *testing.T) {
	dir := t.TempDir()
	sockA := startLocalStatusServer(t, dir, "a", "token-a", "node-a")
	sockB := startLocalStatusServer(t, dir, "b", "token-b", "node-b")
	tokenA := filepath.Join(dir, "a.token")
	tokenB := filepath.Join(dir, "b.token")

	c, err := New(Config{SocketPath: sockA, TokenFile: tokenA})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := c.Status(ctx)
	if err != nil || st.NodeID != "node-a" {
		t.Fatalf("initial status = %+v err=%v", st, err)
	}
	if err := c.SetEndpoint(sockB, tokenB); err != nil {
		t.Fatalf("SetEndpoint: %v", err)
	}
	if got := c.SocketPath(); got != sockB {
		t.Fatalf("socket = %q, want %q", got, sockB)
	}
	st, err = c.Status(ctx)
	if err != nil || st.NodeID != "node-b" {
		t.Fatalf("switched status = %+v err=%v", st, err)
	}
	if err := c.SetEndpoint("", tokenB); err == nil {
		t.Fatal("empty socket must be rejected")
	}
}
