package main

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/lease"
)

func clearDaemonConfigEnv(t *testing.T) {
	t.Helper()
	isolateNodeConfigEnvForTests(t)
	for _, key := range []string{
		"AGENT_MESH_DAEMON", "AGENT_MESH_DEVICE_ID", "AGENT_MESH_NODE_SOCKET",
		"AGENT_MESH_STATE_DIR", "AGENT_MESH_WORKTREE_ID", "AGENT_MESH_SESSION_ID",
	} {
		t.Setenv(key, "")
	}
}

// isolateNodeConfigEnvForTests keeps LoadConfig tests from reading a real user
// config file under ~/.config/agent-mesh/node.json.
func isolateNodeConfigEnvForTests(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv(nodeConfigEnv, "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(home, "config"))
}

func TestLoadConfigScopesDaemonPathsPerDevice(t *testing.T) {
	clearDaemonConfigEnv(t)
	stateDir := t.TempDir()

	legacy, err := LoadConfig([]string{"--daemon", "--state-dir=" + stateDir}, io.Discard)
	if err != nil {
		t.Fatalf("legacy LoadConfig: %v", err)
	}
	if got := filepath.Base(legacy.TokenPath); got != "local-service-daemon.token" {
		t.Fatalf("legacy token = %q", got)
	}
	if got := filepath.Base(legacy.DaemonLockPath()); got != "daemon.lock" {
		t.Fatalf("legacy lock = %q", got)
	}
	if strings.Contains(filepath.Base(legacy.SocketPath), "dev-") {
		t.Fatalf("legacy socket unexpectedly device-scoped: %q", legacy.SocketPath)
	}

	devA, err := LoadConfig([]string{"--daemon", "--state-dir=" + stateDir, "--device-id=dev-a"}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig dev-a: %v", err)
	}
	devB, err := LoadConfig([]string{"--daemon", "--state-dir=" + stateDir, "--device-id=dev-b"}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig dev-b: %v", err)
	}
	if devA.TokenPath == devB.TokenPath || devA.DaemonLockPath() == devB.DaemonLockPath() || devA.SocketPath == devB.SocketPath {
		t.Fatalf("daemon paths collide: A=%+v B=%+v", devA, devB)
	}
	for _, key := range []string{devA.TokenPath, devA.DaemonLockPath(), devA.SocketPath} {
		if !strings.Contains(filepath.Base(key), "dev-a") {
			t.Fatalf("dev-a path not scoped: %q", key)
		}
	}
	if !strings.Contains(filepath.Base(devA.DaemonLockPath()), "daemon-dev-a.lock") {
		t.Fatalf("dev-a daemon lock = %q", devA.DaemonLockPath())
	}
	if got := filepath.Base(devA.TokenPath); got != "local-service-daemon-dev-a.token" {
		t.Fatalf("dev-a token = %q", got)
	}

	// Distinct devices can hold their daemon locks simultaneously; a second
	// daemon for the same device is rejected.
	if err := devA.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	lockA, err := lease.AcquireLocal(devA.DaemonLockPath())
	if err != nil {
		t.Fatalf("AcquireLocal dev-a: %v", err)
	}
	t.Cleanup(func() { _ = lockA.Release() })
	lockB, err := lease.AcquireLocal(devB.DaemonLockPath())
	if err != nil {
		t.Fatalf("AcquireLocal dev-b alongside dev-a: %v", err)
	}
	t.Cleanup(func() { _ = lockB.Release() })
	if again, err := lease.AcquireLocal(devA.DaemonLockPath()); err == nil {
		_ = again.Release()
		t.Fatal("second daemon lock for the same device succeeded")
	}
}

func TestDaemonLockRecoversStalePIDFile(t *testing.T) {
	clearDaemonConfigEnv(t)
	stateDir := t.TempDir()
	cfg, err := LoadConfig([]string{"--daemon", "--state-dir=" + stateDir}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	lockPath := cfg.DaemonLockPath()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// Simulate a SIGKILLed daemon: the lock file exists with a dead PID, but
	// the kernel released the flock/LockFileEx when the process died.
	if err := os.WriteFile(lockPath, []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := lease.AcquireLocal(lockPath)
	if err != nil {
		t.Fatalf("stale lock recovery: %v", err)
	}
	// Windows LockFileEx is exclusive even for reads from the same process, so
	// inspect the PID after releasing the lock (the file is retained).
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != strconv.Itoa(os.Getpid()) {
		t.Fatalf("lock pid = %q, want current pid %d", got, os.Getpid())
	}
	reacquired, err := lease.AcquireLocal(lockPath)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	if err := reacquired.Release(); err != nil {
		t.Fatalf("Release reacquired: %v", err)
	}
}
