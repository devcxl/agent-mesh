package main

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigScopesLocalPathsByWorktree(t *testing.T) {
	isolateNodeConfigEnvForTests(t)
	for _, key := range []string{
		"AGENT_MESH_NODE_SOCKET",
		"AGENT_MESH_STATE_DIR",
		"AGENT_MESH_WORKTREE_ID",
	} {
		t.Setenv(key, "")
	}
	wt1 := "11111111-1111-4111-8111-111111111111"
	wt2 := "22222222-2222-4222-8222-222222222222"
	stateDir := t.TempDir()

	cfg1, err := LoadConfig([]string{"--worktree-id=" + wt1, "--state-dir=" + stateDir}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig wt1: %v", err)
	}
	cfg2, err := LoadConfig([]string{"--worktree-id=" + wt2, "--state-dir=" + stateDir}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig wt2: %v", err)
	}

	if cfg1.SocketPath == cfg2.SocketPath {
		t.Fatalf("socket paths collide: %q", cfg1.SocketPath)
	}
	if !strings.Contains(cfg1.SocketPath, wt1) || !strings.Contains(cfg2.SocketPath, wt2) {
		t.Fatalf("socket paths are not worktree-scoped: %q / %q", cfg1.SocketPath, cfg2.SocketPath)
	}
	if got, want := filepath.Base(cfg1.TokenPath), "local-service-"+wt1+".token"; got != want {
		t.Fatalf("token file = %q, want %q", got, want)
	}
	if cfg1.TokenPath == cfg2.TokenPath {
		t.Fatalf("token paths collide: %q", cfg1.TokenPath)
	}

	// An explicit socket override is respected verbatim.
	cfg3, err := LoadConfig([]string{
		"--worktree-id=" + wt1,
		"--state-dir=" + stateDir,
		"--socket=/tmp/custom-node.sock",
	}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig explicit socket: %v", err)
	}
	if cfg3.SocketPath != "/tmp/custom-node.sock" {
		t.Fatalf("explicit socket = %q", cfg3.SocketPath)
	}
}

type staticHandshakeProbe struct {
	last time.Time
}

func (p staticHandshakeProbe) LastHandshake(context.Context) (time.Time, error) {
	return p.last, nil
}

func TestWGHandshakeReporterStopJoinsGoroutine(t *testing.T) {
	store := newStatusStore(statusSnapshotForTest(time.Unix(1_700_000_000, 0)), time.Now)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stop := startWGHandshakeReporter(context.Background(), staticHandshakeProbe{last: time.Unix(1_700_000_100, 0)}, store, logger)

	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stop function blocked instead of joining the reporter goroutine")
	}
	if store.Snapshot().WGHandshakeAt == "" {
		t.Fatal("reporter did not record the initial handshake sample")
	}
}

func TestWGHandshakeReporterNoopWithoutProbe(t *testing.T) {
	store := newStatusStore(statusSnapshotForTest(time.Unix(1_700_000_000, 0)), time.Now)
	stop := startWGHandshakeReporter(context.Background(), nil, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("noop stop blocked")
	}
}
