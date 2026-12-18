package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/internal/nodelocal"
)

func TestSaveAndReadLocale(t *testing.T) {
	dir := t.TempDir()
	if err := saveLocale(dir, "zh-CN"); err != nil {
		t.Fatal(err)
	}
	got, err := readLocale(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "zh-CN" {
		t.Fatalf("locale = %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, "locale"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("locale mode = %o, want 0600", mode)
	}
	if err := saveLocale(dir, "fr"); err == nil {
		t.Fatal("unsupported locale must be rejected")
	}
	if err := saveLocale(dir, "system"); err != nil {
		t.Fatalf("system locale must persist: %v", err)
	}
	if got, _ := readLocale(dir); got != "system" {
		t.Fatalf("system locale = %q", got)
	}
}

func TestSaveAndReadTheme(t *testing.T) {
	dir := t.TempDir()
	if err := saveTheme(dir, "dark"); err != nil {
		t.Fatal(err)
	}
	got, err := readTheme(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "dark" {
		t.Fatalf("theme = %q", got)
	}
	if err := saveTheme(dir, "neon"); err == nil {
		t.Fatal("unsupported theme must be rejected")
	}
	if err := saveTheme(dir, "system"); err != nil {
		t.Fatal(err)
	}
	if got, _ := readTheme(dir); got != "system" {
		t.Fatalf("system theme = %q", got)
	}
}

func TestSaveAndReadNotifications(t *testing.T) {
	dir := t.TempDir()
	if got, err := readNotifications(dir); err == nil || !got {
		t.Fatalf("missing notifications file must default on, got %v/%v", got, err)
	}
	if err := saveNotifications(dir, false); err != nil {
		t.Fatal(err)
	}
	if got, err := readNotifications(dir); err != nil || got {
		t.Fatalf("notifications = %v/%v, want off", got, err)
	}
	if err := saveNotifications(dir, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := readNotifications(dir); !got {
		t.Fatal("notifications not restored to on")
	}
}

func TestSaveAndReadHubURL(t *testing.T) {
	dir := t.TempDir()
	if err := saveHubURL(dir, "https://hub.example.com/"); err != nil {
		t.Fatal(err)
	}
	got, err := readHubURL(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://hub.example.com" {
		t.Fatalf("hub url = %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, "hub-url"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("hub-url mode = %o, want 0600", mode)
	}
	if err := saveHubURL(dir, "   "); err == nil {
		t.Fatal("empty hub url must be rejected")
	}
}

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func TestResolveNodeSettingsPrecedence(t *testing.T) {
	persisted := app.NodeSettings{Autostart: false, Mode: app.NodeModeSingle, MaxSessions: 4}
	// CLI flags win over env, env wins over persisted, persisted wins over
	// defaults.
	got := resolveNodeSettings(persisted,
		nodeSettingOverrides{Autostart: boolPtr(true), Daemon: boolPtr(false), MaxSessions: intPtr(8)},
		nodeSettingOverrides{Daemon: boolPtr(true), MaxSessions: intPtr(6)},
	)
	want := app.NodeSettings{Autostart: true, Mode: app.NodeModeDaemon, MaxSessions: 6}
	if got != want {
		t.Fatalf("precedence = %+v, want %+v", got, want)
	}

	// Explicit daemon env implies autostart, matching historical CLI behavior.
	got = resolveNodeSettings(persisted, nodeSettingOverrides{Daemon: boolPtr(true)}, nodeSettingOverrides{})
	if got.Mode != app.NodeModeDaemon || !got.Autostart {
		t.Fatalf("daemon env = %+v, want daemon+autostart", got)
	}

	// Persisted daemon intent with autostart off is preserved when no explicit
	// daemon override is supplied.
	persisted = app.NodeSettings{Autostart: false, Mode: app.NodeModeDaemon, MaxSessions: 3}
	got = resolveNodeSettings(persisted, nodeSettingOverrides{}, nodeSettingOverrides{MaxSessions: intPtr(7)})
	if got.Mode != app.NodeModeDaemon || got.Autostart || got.MaxSessions != 7 {
		t.Fatalf("persisted daemon = %+v, want daemon+no-autostart+7", got)
	}

	// A flag disabling daemon turns the mode back to single.
	got = resolveNodeSettings(persisted, nodeSettingOverrides{Daemon: boolPtr(true)}, nodeSettingOverrides{Daemon: boolPtr(false)})
	if got.Mode != app.NodeModeSingle {
		t.Fatalf("flag daemon=false = %+v, want single", got)
	}

	// Empty persisted mode defaults to daemon.
	got = resolveNodeSettings(app.NodeSettings{}, nodeSettingOverrides{}, nodeSettingOverrides{})
	if got.Mode != app.NodeModeDaemon || got.MaxSessions != app.DefaultNodeMaxSessions {
		t.Fatalf("empty default = %+v, want daemon/%d", got, app.DefaultNodeMaxSessions)
	}

	// Persisted file settings survive a round trip through resolve.
	dir := t.TempDir()
	if err := app.WriteNodeSettingsFile(nodeSettingsPath(dir), app.NodeSettings{Autostart: true, Mode: app.NodeModeDaemon, MaxSessions: 5}); err != nil {
		t.Fatal(err)
	}
	saved, ok, err := app.ReadNodeSettingsFile(nodeSettingsPath(dir))
	if err != nil || !ok {
		t.Fatalf("read persisted = %v/%v", ok, err)
	}
	if saved != (app.NodeSettings{Autostart: true, Mode: app.NodeModeDaemon, MaxSessions: 5}) {
		t.Fatalf("persisted = %+v", saved)
	}
}

func TestResolveDesktopDataDirIsolatesDevices(t *testing.T) {
	base := t.TempDir()
	if got := resolveDesktopDataDir(base, "dev-a", false); got != base {
		t.Fatalf("default data dir = %q, want %q", got, base)
	}
	dirA := resolveDesktopDataDir(base, "dev-a", true)
	dirB := resolveDesktopDataDir(base, "dev-b", true)
	if dirA == dirB || dirA == base || dirB == base {
		t.Fatalf("device data dirs not isolated: %q %q base=%q", dirA, dirB, base)
	}
	if !strings.Contains(dirA, filepath.Join("devices", nodelocal.DeviceScope("dev-a"))) {
		t.Fatalf("dev-a dir = %q", dirA)
	}
	// Settings written for one device do not overwrite the other.
	if err := app.WriteNodeSettingsFile(nodeSettingsPath(dirA), app.NodeSettings{Autostart: true, Mode: app.NodeModeDaemon, MaxSessions: 2}); err != nil {
		t.Fatal(err)
	}
	if err := app.WriteNodeSettingsFile(nodeSettingsPath(dirB), app.NodeSettings{Autostart: false, Mode: app.NodeModeSingle, MaxSessions: 4}); err != nil {
		t.Fatal(err)
	}
	a, _, _ := app.ReadNodeSettingsFile(nodeSettingsPath(dirA))
	b, _, _ := app.ReadNodeSettingsFile(nodeSettingsPath(dirB))
	if a.Mode != app.NodeModeDaemon || a.MaxSessions != 2 || b.Mode != app.NodeModeSingle || b.MaxSessions != 4 {
		t.Fatalf("per-device settings collided: a=%+v b=%+v", a, b)
	}
	// A legacy install whose root device-id already matches keeps the flat
	// layout for backward compatibility.
	if err := os.WriteFile(filepath.Join(base, "device-id"), []byte("legacy-dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveDesktopDataDir(base, "legacy-dev", true); got != base {
		t.Fatalf("legacy explicit device dir = %q, want %q", got, base)
	}
	if got := resolveDesktopDataDir(base, "new-dev", true); got == base {
		t.Fatal("new explicit device must not share the legacy root layout")
	}
}

func TestDesktopNodeEndpointDefaultsPerModeAndDevice(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("AGENT_MESH_STATE_DIR", stateDir)
	cfg := config{NodeDeviceID: "dev-a"}

	singleSock, singleToken := desktopNodeEndpoints(cfg, app.NodeModeSingle)
	if singleSock != nodeclient.DefaultSocketPath() {
		t.Fatalf("single default socket = %q, want %q", singleSock, nodeclient.DefaultSocketPath())
	}
	if singleToken != filepath.Join(stateDir, "local-service.token") {
		t.Fatalf("single default token = %q", singleToken)
	}
	daemonSock, daemonToken := desktopNodeEndpoints(cfg, app.NodeModeDaemon)
	if !strings.Contains(filepath.Base(daemonSock), "daemon-dev-a") {
		t.Fatalf("daemon default socket = %q, want daemon-dev-a scoped", daemonSock)
	}
	if filepath.Base(daemonToken) != "local-service-daemon-dev-a.token" {
		t.Fatalf("daemon default token = %q", daemonToken)
	}
	if daemonSock == singleSock || daemonToken == singleToken {
		t.Fatalf("mode endpoints collide: single=%q/%q daemon=%q/%q", singleSock, singleToken, daemonSock, daemonToken)
	}

	cfg.nodeSocketExplicit = true
	cfg.nodeTokenExplicit = true
	cfg.NodeSocket = "/tmp/explicit.sock"
	cfg.NodeTokenFile = "/tmp/explicit.token"
	gotSock, gotToken := desktopNodeEndpoints(cfg, app.NodeModeDaemon)
	if gotSock != "/tmp/explicit.sock" || gotToken != "/tmp/explicit.token" {
		t.Fatalf("explicit endpoint overridden: %q %q", gotSock, gotToken)
	}
}

func TestDesktopNodeEndpointsUsesDiscoveredConfig(t *testing.T) {
	cfg := config{
		NodeConfigPath:     "/etc/agent-node/node.json",
		NodeConfigSource:   nodelocal.ConfigSourceSystem,
		NodeConfigSocket:   "/run/agent-node/agent-node.sock",
		NodeConfigStateDir: "/var/lib/agent-node",
		NodeConfigDeviceID: "sys-dev-1",
	}
	sock, tok := desktopNodeEndpoints(cfg, app.NodeModeDaemon)
	if sock != "/run/agent-node/agent-node.sock" {
		t.Fatalf("discovered socket = %q", sock)
	}
	wantTok := nodelocal.DaemonTokenPath("/var/lib/agent-node", "sys-dev-1")
	if tok != wantTok {
		t.Fatalf("discovered token = %q, want %q", tok, wantTok)
	}
}
