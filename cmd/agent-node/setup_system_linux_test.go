//go:build linux

package main

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareSystemContextSelectsInvokingUserAndFallback(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Skipf("user.Current unavailable: %v", err)
	}
	root := t.TempDir()
	t.Setenv("SUDO_USER", cur.Username)
	sc, err := prepareSystemContext(&setupOptions{System: true, SystemRoot: root})
	if err != nil {
		t.Fatalf("prepareSystemContext with SUDO_USER: %v", err)
	}
	if sc.ServiceUser.Username != cur.Username || sc.ServiceUser.Dedicated {
		t.Fatalf("service user = %+v, want invoking user %s", sc.ServiceUser, cur.Username)
	}
	if sc.Root != root || sc.UnitPath != defaultSystemUnitPath || sc.BinaryPath != defaultSystemBinaryPath {
		t.Fatalf("system context paths = %+v", sc)
	}
	if got := sc.physical("/etc/agent-node/node.json"); got != filepath.Join(root, "etc", "agent-node", "node.json") {
		t.Fatalf("physical path = %q", got)
	}
	if os.Geteuid() != 0 && cur.Username != "root" {
		// Pure root/no SUDO_USER fallback is tested as a synthetic dedicated user
		// in --system-root test mode (no host account mutation).
		t.Setenv("SUDO_USER", "")
		fallback, err := prepareSystemContext(&setupOptions{System: true, SystemRoot: root})
		if err != nil {
			t.Fatalf("prepareSystemContext fallback: %v", err)
		}
		if !fallback.ServiceUser.Dedicated || fallback.ServiceUser.Username != defaultSystemUser {
			t.Fatalf("fallback service user = %+v", fallback.ServiceUser)
		}
		if !strings.Contains(renderSystemdUnit(systemdUnitParams{
			User: fallback.ServiceUser.Username, Group: fallback.ServiceUser.Group,
		}), "User=agent-mesh-node") {
			t.Fatal("fallback unit does not use agent-mesh-node")
		}
	}
}

func TestPrepareSystemContextRequiresRootWithoutTestRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	t.Setenv("SUDO_USER", "")
	if _, err := prepareSystemContext(&setupOptions{System: true}); err == nil || !strings.Contains(err.Error(), "requires root") {
		t.Fatalf("non-root --system error = %v", err)
	}
}

func TestSystemdAnalyzeVerifyRenderedUnit(t *testing.T) {
	bin, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze not installed")
	}
	cur, err := user.Current()
	if err != nil {
		t.Skipf("user.Current unavailable: %v", err)
	}
	dir := t.TempDir()
	execPath := filepath.Join(dir, "agent-node")
	if err := os.WriteFile(execPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "node.json")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unit := renderSystemdUnit(systemdUnitParams{
		User:          cur.Username,
		Group:         cur.Username,
		BinaryPath:    execPath,
		ConfigPath:    configPath,
		StateDir:      stateDir,
		RuntimeDir:    filepath.Join(dir, "run"),
		WorktreePaths: []string{dir},
	})
	unitPath := filepath.Join(dir, "agent-node.service")
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "verify", unitPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("systemd-analyze verify failed: %v\n%s\n%s", err, out, unit)
	}
}
