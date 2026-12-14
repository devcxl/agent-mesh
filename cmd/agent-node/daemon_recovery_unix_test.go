//go:build linux || darwin

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDaemonStaleSocketReplacedWithoutStealingLiveSocket(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "agent-node-daemon.sock")

	// Leave a stale socket file like a SIGKILLed daemon does.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatalf("close stale socket: %v", err)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("stale socket missing: %v", err)
	}

	live, err := ListenLocal(sock)
	if err != nil {
		t.Fatalf("ListenLocal over stale socket: %v", err)
	}
	defer func() { _ = live.Close() }()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("live socket missing: %v", err)
	}

	// A second listener must not remove/steal the live daemon's socket.
	if second, err := ListenLocal(sock); err == nil {
		_ = second.Close()
		t.Fatal("second ListenLocal stole a live daemon socket")
	} else if !strings.Contains(err.Error(), "already served") {
		t.Fatalf("second ListenLocal error = %v, want live-socket refusal", err)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("live socket no longer accepts connections: %v", err)
	}
	_ = conn.Close()
}

func TestDaemonTokenFileReplacesStaleToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "local-service-daemon.token")
	if err := writeTokenFile(path, "stale-token"); err != nil {
		t.Fatalf("write stale token: %v", err)
	}
	if err := writeTokenFile(path, "fresh-token"); err != nil {
		t.Fatalf("replace token: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "fresh-token" {
		t.Fatalf("token = %q, want fresh-token", strings.TrimSpace(string(data)))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("token mode = %o, want 0600", mode)
	}
}
