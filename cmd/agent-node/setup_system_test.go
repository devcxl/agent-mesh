//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemdEscapeArgAndPath(t *testing.T) {
	cases := map[string]string{
		"/srv/work":               "/srv/work",
		"/srv/my work/repo":       `"/srv/my work/repo"`,
		"/srv/a\"b":               `"/srv/a\"b"`,
		"/srv/a\\b":               `"/srv/a\\b"`,
		"/srv/100%/repo":          "/srv/100%%/repo",
		`/srv/100% "quoted"/repo`: `"/srv/100%% \"quoted\"/repo"`,
		"":                        `""`,
	}
	for input, want := range cases {
		if got := systemdEscapeArg(input); got != want {
			t.Fatalf("systemdEscapeArg(%q) = %q, want %q", input, got, want)
		}
	}
	if got := systemdEscapePath("/srv/a b/./c"); got != `"/srv/a b/c"` {
		t.Fatalf("systemdEscapePath = %q", got)
	}
}

func TestRenderSystemdUnitHardeningAndWorktreePaths(t *testing.T) {
	unit := renderSystemdUnit(systemdUnitParams{
		ServiceName:   "agent-node",
		User:          "alice",
		Group:         "alice",
		BinaryPath:    "/usr/local/bin/agent-node",
		ConfigPath:    "/etc/agent-node/node.json",
		StateDir:      "/var/lib/agent-node",
		RuntimeDir:    "/run/agent-node",
		WorktreePaths: []string{`/srv/agent worktrees/a"b%c`, "/srv/agent-worktrees/two", "/srv/agent-worktrees/two"},
	})
	for _, want := range []string{
		"User=alice\n",
		"Group=alice\n",
		"ExecStart=/usr/local/bin/agent-node --config /etc/agent-node/node.json\n",
		"StateDirectory=agent-node\n",
		"RuntimeDirectory=agent-node\n",
		"NoNewPrivileges=true\n",
		"PrivateTmp=true\n",
		"ProtectSystem=strict\n",
		"ProtectHome=true\n",
		"CapabilityBoundingSet=\n",
		"Restart=on-failure\n",
		`ReadWritePaths=/run/agent-node "/srv/agent worktrees/a\"b%%c" /srv/agent-worktrees/two /var/lib/agent-node`,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "MemoryDenyWriteExecute") && strings.Contains(unit, "\nMemoryDenyWriteExecute=") {
		t.Fatalf("unit must not enable MemoryDenyWriteExecute:\n%s", unit)
	}
}

func TestRenderSystemdUnitProtectHomeAndCustomDirs(t *testing.T) {
	unit := renderSystemdUnit(systemdUnitParams{
		User:          "agent-mesh-node",
		Group:         "agent-mesh-node",
		WorktreePaths: []string{"/home/alice/project"},
		StateDir:      "/srv/state dir",
		RuntimeDir:    "/srv/run dir",
	})
	if !strings.Contains(unit, "User=agent-mesh-node\n") || !strings.Contains(unit, "Group=agent-mesh-node\n") {
		t.Fatalf("dedicated user missing:\n%s", unit)
	}
	if !strings.Contains(unit, "ProtectHome=false\n") {
		t.Fatalf("ProtectHome should be disabled for home worktree:\n%s", unit)
	}
	if strings.Contains(unit, "StateDirectory=agent-node") || strings.Contains(unit, "RuntimeDirectory=agent-node") {
		t.Fatalf("custom dirs should not emit StateDirectory/RuntimeDirectory=agent-node:\n%s", unit)
	}
	if !strings.Contains(unit, `ReadWritePaths=/home/alice/project "/srv/run dir" "/srv/state dir"`) {
		t.Fatalf("custom dirs/escaped worktree missing:\n%s", unit)
	}
	if !strings.Contains(unit, `WorkingDirectory="/srv/state dir"`) {
		t.Fatalf("custom working directory missing:\n%s", unit)
	}
}

func TestWriteSetupFilesModesAtomicAndNoSecretLeak(t *testing.T) {
	dir := t.TempDir()
	targets := setupFileTargets{
		ConfigPath: filepath.Join(dir, "cfg", "node.json"),
		TokenPath:  filepath.Join(dir, "cfg", "node.token"),
		KeyPath:    filepath.Join(dir, "cfg", "node.key"),
		StateDir:   filepath.Join(dir, "state"),
	}
	cfg := &NodeConfigFile{
		HubURL:           setupStrPtr("http://127.0.0.1:7443"),
		TokenFile:        setupStrPtr(targets.TokenPath),
		WGPrivateKeyFile: setupStrPtr(targets.KeyPath),
		Daemon:           setupBoolPtr(true),
	}
	if err := writeSetupFiles(targets, cfg, "session-secret-token", "private-wg-key", nil); err != nil {
		t.Fatalf("writeSetupFiles: %v", err)
	}
	for _, path := range []string{targets.TokenPath, targets.KeyPath, targets.ConfigPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", path, info.Mode().Perm())
		}
	}
	configRaw, _ := os.ReadFile(targets.ConfigPath)
	if strings.Contains(string(configRaw), "session-secret-token") || strings.Contains(string(configRaw), "private-wg-key") {
		t.Fatalf("secret leaked into config: %s", configRaw)
	}
	tokenRaw, _ := os.ReadFile(targets.TokenPath)
	if strings.TrimSpace(string(tokenRaw)) != "session-secret-token" {
		t.Fatalf("token file = %q", tokenRaw)
	}
	keyRaw, _ := os.ReadFile(targets.KeyPath)
	if strings.TrimSpace(string(keyRaw)) != "private-wg-key" {
		t.Fatalf("key file = %q", keyRaw)
	}
	// Failure before staging must leave an existing config untouched.
	badTargets := targets
	badTargets.StateDir = filepath.Join(targets.ConfigPath, "not-a-dir")
	if err := writeSetupFiles(badTargets, cfg, "new-token", "new-key", nil); err == nil {
		t.Fatal("writeSetupFiles with invalid state dir succeeded")
	}
	afterRaw, _ := os.ReadFile(targets.ConfigPath)
	if string(afterRaw) != string(configRaw) {
		t.Fatal("existing config changed on failed write")
	}
	tokenAfter, _ := os.ReadFile(targets.TokenPath)
	if strings.TrimSpace(string(tokenAfter)) != "session-secret-token" {
		t.Fatal("existing token changed on failed write")
	}
	entries, _ := os.ReadDir(filepath.Dir(targets.ConfigPath))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".setup-") || strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
}
