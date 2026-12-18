package nodelocal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverNodeConfigReadsUserConfig(t *testing.T) {
	cfgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	t.Setenv(EnvNodeConfig, "")

	userCfg := filepath.Join(cfgRoot, "agent-mesh", "node.json")
	if err := os.MkdirAll(filepath.Dir(userCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{
		"hub_url": "http://127.0.0.1:7443",
		"device_id": "dev-1",
		"state_dir": "state",
		"socket": "./run/node.sock",
		"daemon": true,
		"max_sessions": 6
	}`
	if err := os.WriteFile(userCfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	got, found, err := DiscoverNodeConfig("")
	if err != nil {
		t.Fatalf("DiscoverNodeConfig: %v", err)
	}
	if !found {
		t.Fatal("expected discovered user node.json")
	}
	if got.Source != ConfigSourceUser || got.Path != userCfg {
		t.Fatalf("source/path = %q / %q", got.Source, got.Path)
	}
	if got.DeviceID != "dev-1" || !got.Daemon || got.MaxSessions != 6 {
		t.Fatalf("unexpected metadata: %+v", got)
	}
	wantSocket := filepath.Join(filepath.Dir(userCfg), "run", "node.sock")
	if got.Socket != wantSocket {
		t.Fatalf("socket = %q, want %q", got.Socket, wantSocket)
	}
	wantToken := DaemonTokenPath(filepath.Join(filepath.Dir(userCfg), "state"), "dev-1")
	if got.TokenFile != wantToken {
		t.Fatalf("token = %q, want %q", got.TokenFile, wantToken)
	}
}

func TestDiscoverNodeConfigEnvOverridesUser(t *testing.T) {
	cfgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	envCfg := filepath.Join(t.TempDir(), "custom-node.json")
	if err := os.WriteFile(envCfg, []byte(`{"hub_url":"https://hub.example.com","daemon":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvNodeConfig, envCfg)

	got, found, err := DiscoverNodeConfig("")
	if err != nil || !found {
		t.Fatalf("DiscoverNodeConfig = (%v, %v, %v)", got, found, err)
	}
	if got.Source != ConfigSourceEnv || got.Path != envCfg || got.Daemon {
		t.Fatalf("unexpected env summary: %+v", got)
	}
}
