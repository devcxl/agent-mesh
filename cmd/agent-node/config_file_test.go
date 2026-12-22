package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isolateNodeConfigEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		if strings.HasPrefix(key, "AGENT_MESH_") {
			t.Setenv(key, "")
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", "")
}

func TestLoadConfigFromFileAndRelativePaths(t *testing.T) {
	isolateNodeConfigEnv(t)
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "conf")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Relative secret files resolve against the config directory.
	if err := os.WriteFile(filepath.Join(cfgDir, "node.token"), []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "node.key"), []byte("file-private-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := map[string]any{
		"hub_url":             "http://127.0.0.1:7443/",
		"token_file":          "node.token",
		"workspace_id":        "11111111-1111-4111-8111-111111111111",
		"device_id":           "22222222-2222-4222-8222-222222222222",
		"daemon":              true,
		"max_sessions":        3,
		"state_dir":           "state",
		"socket":              "run/node.sock",
		"worktree_dir":        "work",
		"mcp_config":          "mcp.json",
		"a2a_root":            "a2a",
		"wg_enabled":          true,
		"wg_private_key_file": "node.key",
		"wg_hub_public_key":   "hub-pub",
		"fallback_url":        "https://hub.example.com",
		"worktrees":           []map[string]any{{"path": "work", "branch": "main"}},
		"token_expires_at":    "2030-01-02T03:04:05Z",
	}
	raw, _ := json.MarshalIndent(file, "", "  ")
	cfgPath := filepath.Join(cfgDir, "node.json")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--config", cfgPath}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HubURL != "http://127.0.0.1:7443" || cfg.Token != "file-token" || cfg.WGPrivateKey != "file-private-key" {
		t.Fatalf("config hub/token/key = %q/%q/%q", cfg.HubURL, cfg.Token, cfg.WGPrivateKey)
	}
	if !cfg.Daemon || cfg.MaxSessions != 3 || !cfg.WGEnabled {
		t.Fatalf("config daemon/max/wg = %v/%d/%v", cfg.Daemon, cfg.MaxSessions, cfg.WGEnabled)
	}
	wantState := filepath.Join(cfgDir, "state")
	if cfg.StateDir != wantState {
		t.Fatalf("state_dir = %q, want %q", cfg.StateDir, wantState)
	}
	if cfg.SocketPath != filepath.Join(cfgDir, "run", "node.sock") {
		t.Fatalf("socket = %q", cfg.SocketPath)
	}
	if !strings.HasPrefix(cfg.TokenPath, wantState) || !strings.Contains(cfg.TokenPath, "daemon") {
		t.Fatalf("token path = %q, want daemon scoped under state dir", cfg.TokenPath)
	}
	if cfg.WorktreeDir != filepath.Join(cfgDir, "work") || cfg.MCPConfigPath != filepath.Join(cfgDir, "mcp.json") {
		t.Fatalf("worktree_dir/mcp_config = %q/%q", cfg.WorktreeDir, cfg.MCPConfigPath)
	}
	if cfg.A2ARoot != filepath.Join(cfgDir, "a2a") {
		t.Fatalf("a2a_root = %q", cfg.A2ARoot)
	}
	if cfg.WGPrivateKeyFile != filepath.Join(cfgDir, "node.key") {
		t.Fatalf("wg_private_key_file = %q", cfg.WGPrivateKeyFile)
	}
	if len(cfg.Worktrees) != 1 || cfg.Worktrees[0].Path != filepath.Join(cfgDir, "work") {
		t.Fatalf("worktrees = %+v", cfg.Worktrees)
	}
	if cfg.TokenExpiresAt != "2030-01-02T03:04:05Z" || !cfg.ConfigFileFound {
		t.Fatalf("metadata = %q found=%v", cfg.TokenExpiresAt, cfg.ConfigFileFound)
	}
}

func TestLoadConfigPrecedenceFlagEnvConfigDefault(t *testing.T) {
	isolateNodeConfigEnv(t)
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "node.token")
	if err := os.WriteFile(tokenPath, []byte("config-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "node.key")
	if err := os.WriteFile(keyPath, []byte("config-wg-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "node.json")
	raw := `{"hub_url":"http://config-hub:7443","token_file":"node.token","workspace_id":"11111111-1111-4111-8111-111111111111","max_sessions":3,"daemon":true,"wg_enabled":true,"wg_private_key_file":"node.key"}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	// config < env
	t.Setenv("AGENT_MESH_HUB_URL", "http://env-hub:7443")
	t.Setenv("AGENT_MESH_MAX_SESSIONS", "5")
	cfg, err := LoadConfig([]string{"--config", cfgPath}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig config+env: %v", err)
	}
	if cfg.HubURL != "http://env-hub:7443" || cfg.MaxSessions != 5 {
		t.Fatalf("env did not override config: hub=%q max=%d", cfg.HubURL, cfg.MaxSessions)
	}
	// env < explicit flag
	cfg, err = LoadConfig([]string{"--config", cfgPath, "--hub-url", "http://flag-hub:7443", "--max-sessions", "6"}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig config+env+flag: %v", err)
	}
	if cfg.HubURL != "http://flag-hub:7443" || cfg.MaxSessions != 6 {
		t.Fatalf("flag did not override env/config: hub=%q max=%d", cfg.HubURL, cfg.MaxSessions)
	}
	// env raw token/key beat config file refs unless an explicit file flag is set.
	t.Setenv("AGENT_MESH_TOKEN", "env-raw-token")
	t.Setenv("AGENT_MESH_WG_PRIVATE_KEY", "env-raw-wg-key")
	cfg, err = LoadConfig([]string{"--config", cfgPath}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig env token/key: %v", err)
	}
	if cfg.Token != "env-raw-token" || cfg.WGPrivateKey != "env-raw-wg-key" {
		t.Fatalf("env raw secrets did not win: token=%q key=%q", cfg.Token, cfg.WGPrivateKey)
	}
	otherToken := filepath.Join(dir, "other.token")
	otherKey := filepath.Join(dir, "other.key")
	if err := os.WriteFile(otherToken, []byte("flag-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherKey, []byte("flag-wg-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig([]string{"--config", cfgPath, "--token-file", otherToken, "--wg-private-key-file", otherKey}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig flag files: %v", err)
	}
	if cfg.Token != "flag-token" || cfg.WGPrivateKey != "flag-wg-key" {
		t.Fatalf("explicit file flags did not win over env raw: token=%q key=%q", cfg.Token, cfg.WGPrivateKey)
	}
}

func TestLoadConfigMissingConfigAndDefaultsUnchanged(t *testing.T) {
	isolateNodeConfigEnv(t)
	cfg, err := LoadConfig(nil, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig default missing: %v", err)
	}
	if cfg.ConfigFileFound || cfg.HubURL != "" || cfg.Token != "" || cfg.Daemon || cfg.MaxSessions != defaultMaxSessions || cfg.Follow {
		t.Fatalf("default config changed: %+v", cfg)
	}
	if cfg.ProtocolVersion != "v1" || cfg.LeaseSeconds != 60 || cfg.ExecutionTimeoutSeconds != 300 || cfg.WGMeshCIDR != "10.66.0.0/16" || cfg.FallbackPath != "/v1/node/tunnel" {
		t.Fatalf("default runtime fields changed: %+v", cfg)
	}
	missing := filepath.Join(t.TempDir(), "missing.json")
	_, err = LoadConfig([]string{"--config", missing}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "config file not found") {
		t.Fatalf("explicit missing config error = %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadConfig([]string{"--config", bad}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "parse config") {
		t.Fatalf("invalid config error = %v", err)
	}
}

func TestSaveNodeConfigFileAtomic0600NoSecretFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.json")
	if err := os.WriteFile(path, []byte(`{"old":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &NodeConfigFile{
		HubURL:           setupStrPtr("http://127.0.0.1:7443"),
		TokenFile:        setupStrPtr("/etc/agent-node/node.token"),
		WGPrivateKeyFile: setupStrPtr("/etc/agent-node/node.key"),
		Daemon:           setupBoolPtr(true),
		MaxSessions:      setupIntPtr(4),
		Worktrees:        []ConfigWorktree{{Path: "/srv/work", Branch: "main"}},
	}
	if err := saveNodeConfigFile(path, cfg); err != nil {
		t.Fatalf("saveNodeConfigFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %04o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("saved config is not valid JSON: %v", err)
	}
	for _, forbidden := range []string{"token", "password", "wg_private_key", "session_token", "enroll_token"} {
		if _, exists := decoded[forbidden]; exists {
			t.Fatalf("saved config contains forbidden secret field %q: %s", forbidden, raw)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") || strings.Contains(e.Name(), ".setup-") {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}
}

func TestLoadConfigHandoffOverridesDaemonConfig(t *testing.T) {
	isolateNodeConfigEnv(t)
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "node.token")
	if err := os.WriteFile(tokenPath, []byte("handoff-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "worktree")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "node.json")
	raw := `{"hub_url":"http://127.0.0.1:7443","token_file":"` + tokenPath + `","workspace_id":"11111111-1111-4111-8111-111111111111","daemon":true,"max_sessions":4}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	// Desktop handoff forces single-session mode even though setup writes daemon=true.
	t.Setenv("AGENT_MESH_DAEMON", "1")
	cfg, err := LoadConfig([]string{
		"--config", cfgPath,
		"--daemon=false",
		"--follow=false",
		"--workspace-id", "11111111-1111-4111-8111-111111111111",
		"--session-id", "22222222-2222-4222-8222-222222222222",
		"--worktree-id", "33333333-3333-4333-8333-333333333333",
		"--worktree-dir", workDir,
	}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig handoff: %v", err)
	}
	if cfg.Daemon || cfg.Follow {
		t.Fatalf("handoff flags did not override config/env: daemon=%v follow=%v", cfg.Daemon, cfg.Follow)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("handoff config should validate as single-session: %v", err)
	}
	if cfg.Token != "handoff-token" || cfg.WorktreeDir != workDir || cfg.WorktreeID != "33333333-3333-4333-8333-333333333333" {
		t.Fatalf("handoff config = %+v", cfg)
	}
}
