package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/nodelocal"
)

func fakeDeviceJWT(t *testing.T, exp time.Time, deviceID string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadObj := map[string]any{
		"exp": exp.Unix(),
		"iat": time.Now().Add(-time.Hour).Unix(),
		"did": deviceID,
		"typ": "device",
	}
	payload, err := json.Marshal(payloadObj)
	if err != nil {
		t.Fatal(err)
	}
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
}

func TestInspectDeviceToken(t *testing.T) {
	did := uuid.NewString()
	future := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	token := fakeDeviceJWT(t, future, did)
	info, err := inspectDeviceToken(token)
	if err != nil {
		t.Fatalf("inspectDeviceToken: %v", err)
	}
	if info.DeviceID != did || !info.ExpiresAt.Equal(future) {
		t.Fatalf("token info = %+v", info)
	}
	if deviceTokenExpired(info, time.Now().UTC()) {
		t.Fatal("future token marked expired")
	}
	expired, _ := inspectDeviceToken(fakeDeviceJWT(t, time.Now().Add(-time.Hour), did))
	if !deviceTokenExpired(expired, time.Now().UTC()) {
		t.Fatal("expired token not detected")
	}
	for _, bad := range []string{"", "not-a-jwt", "a.b", "a.!!!.c"} {
		_, err := inspectDeviceToken(bad)
		if err == nil {
			t.Fatalf("inspectDeviceToken(%q) succeeded", bad)
		}
		if strings.Contains(err.Error(), bad) && bad != "" {
			t.Fatalf("error leaked token material: %v", err)
		}
	}
	// token without exp fails closed.
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(`{"did":"x","typ":"device"}`))
	if _, err := inspectDeviceToken(h + "." + p + ".s"); err == nil {
		t.Fatal("token without exp accepted")
	}
}

func TestCheckConfigHasNoSecrets(t *testing.T) {
	okCfg := []byte(`{"hub_url":"http://127.0.0.1:7443","token_file":"/etc/agent-node/node.token","wg_private_key_file":"/etc/agent-node/node.key","token_expires_at":"2030-01-01T00:00:00Z"}`)
	if err := checkConfigHasNoSecrets(okCfg); err != nil {
		t.Fatalf("valid config flagged: %v", err)
	}
	for _, bad := range []string{
		`{"token":"secret"}`,
		`{"password":"hunter2"}`,
		`{"wg_private_key":"base64key"}`,
		`{"session_token":"jwt"}`,
		`{"enrollment_token":"enroll"}`,
	} {
		if err := checkConfigHasNoSecrets([]byte(bad)); err == nil {
			t.Fatalf("secret field accepted in %s", bad)
		}
	}
	if err := checkConfigHasNoSecrets([]byte(`{bad`)); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestCheckPrivateFileMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if c := checkPrivateFileMode(path); c != nil {
		t.Fatalf("0600 file flagged: %+v", c)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if c := checkPrivateFileMode(path); c == nil || c.Status != "fail" || !strings.Contains(c.Detail, "0600") {
		t.Fatalf("0644 file check = %+v", c)
	}
}

func TestRenderStatusTextNoSecrets(t *testing.T) {
	cfg := &Config{ConfigPath: "/tmp/node.json", HubURL: "http://127.0.0.1:7443", SocketPath: "/tmp/node.sock", Daemon: true, Token: "must-not-appear-token"}
	status := map[string]any{
		"state":           "running",
		"version":         "1.2.3",
		"node_id":         "node-a",
		"max_sessions":    json.Number("4"),
		"active_sessions": json.Number("1"),
		"last_error":      "none",
		"sessions": []any{
			map[string]any{"session_id": "s1", "kind": "queued", "state": "starting", "worktree_id": "wt1"},
			map[string]any{"session_id": "s2", "kind": "pending_turn", "state": "failed", "last_error": "boom"},
		},
	}
	if statusMode(cfg, status) != "daemon" {
		t.Fatalf("statusMode = %q", statusMode(cfg, status))
	}
	var buf bytes.Buffer
	renderStatusText(&buf, statusReport{
		ConfigPath: cfg.ConfigPath,
		Mode:       statusMode(cfg, status),
		HubURL:     cfg.HubURL,
		Socket:     cfg.SocketPath,
		Status:     status,
	})
	out := buf.String()
	for _, want := range []string{
		"Config:       /tmp/node.json",
		"Mode:         daemon",
		"State:        running",
		"Session cap:  1 active / max 4",
		"session=s1 kind=queued state=starting worktree=wt1",
		"session=s2 kind=pending_turn state=failed error=boom",
		"Last error:   none",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "must-not-appear-token") {
		t.Fatalf("status output leaked token:\n%s", out)
	}
	if statusMode(&Config{Follow: true}, map[string]any{}) != "follow" || statusMode(&Config{}, map[string]any{}) != "single-session" {
		t.Fatal("statusMode non-daemon mismatch")
	}
}

type fakeDoctorHub struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	worktrees int
}

func (f *fakeDoctorHub) ListWorktrees(context.Context, *connect.Request[hubv1.ListWorktreesRequest]) (*connect.Response[hubv1.ListWorktreesResponse], error) {
	out := make([]*hubv1.Worktree, 0, f.worktrees)
	for i := 0; i < f.worktrees; i++ {
		out = append(out, &hubv1.Worktree{Id: uuid.NewString()})
	}
	return connect.NewResponse(&hubv1.ListWorktreesResponse{Worktrees: out}), nil
}

func newDoctorTestEnv(t *testing.T) (cfgPath, token, keyPath, secretToken, secretKey string, restoreStateDir string) {
	t.Helper()
	isolateNodeConfigEnv(t)
	dir := t.TempDir()
	repo, _ := initGitTestRepo(t, dir, "repo", "main")
	canonical, _ := canonicalExistingPath(repo)

	hubPath, hubHandler := hubv1connect.NewHubControlServiceHandler(&fakeDoctorHub{worktrees: 1})
	mux := http.NewServeMux()
	mux.Handle(hubPath, hubHandler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	deviceID := uuid.NewString()
	secretToken = fakeDeviceJWT(t, time.Now().Add(24*time.Hour), deviceID)
	secretKeyPair, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(dir, "node.json")
	token = filepath.Join(dir, "node.token")
	keyPath = filepath.Join(dir, "node.key")
	if err := os.WriteFile(token, []byte(secretToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(secretKeyPair.PrivateKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")
	restoreStateDir = filepath.Join(stateDir, "restore-state")
	cfg := &NodeConfigFile{
		HubURL:           setupStrPtr(srv.URL),
		TokenFile:        setupStrPtr(token),
		WorkspaceID:      setupStrPtr(uuid.NewString()),
		DeviceID:         setupStrPtr(deviceID),
		Daemon:           setupBoolPtr(true),
		MaxSessions:      setupIntPtr(4),
		StateDir:         setupStrPtr(stateDir),
		WGEnabled:        setupBoolPtr(false),
		WGPrivateKeyFile: setupStrPtr(keyPath),
		TokenExpiresAt:   setupStrPtr(time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)),
		Worktrees:        []ConfigWorktree{{ID: uuid.NewString(), Path: canonical, Branch: "main", BaseBranch: "main"}},
	}
	if err := saveNodeConfigFile(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	return cfgPath, token, keyPath, secretToken, secretKeyPair.PrivateKey, restoreStateDir
}

func TestDoctorPassesAndNeverPrintsSecrets(t *testing.T) {
	cfgPath, _, _, secretToken, secretKey, restoreStateDir := newDoctorTestEnv(t)
	var stdout, stderr bytes.Buffer
	if err := runDoctor(context.Background(), []string{"--config", cfgPath, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("runDoctor: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	out := stdout.String() + stderr.String()
	for _, secret := range []string{secretToken, secretKey} {
		if strings.Contains(out, secret) {
			t.Fatalf("doctor output leaked secret: %s", out)
		}
	}
	var payload struct {
		OK     bool          `json:"ok"`
		Checks []doctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("doctor JSON: %v\n%s", err, stdout.String())
	}
	if !payload.OK {
		t.Fatalf("doctor JSON ok=false: %s", stdout.String())
	}
	statusByName := map[string]string{}
	for _, c := range payload.Checks {
		statusByName[c.Name] = c.Status
	}
	requiredChecks := []string{"config", "config_secrets", "device_token", "device_token_expiry", "wg_key", "worktree", "hub_reachability", "hub_auth", "restore_state"}
	if runtime.GOOS != "windows" {
		requiredChecks = append(requiredChecks, "config_mode", "device_token_mode", "wg_key_mode")
	}
	for _, name := range requiredChecks {
		if statusByName[name] == "" {
			t.Fatalf("missing doctor check %q in %v", name, statusByName)
		}
		if statusByName[name] == "fail" {
			t.Fatalf("check %q failed: %s", name, stdout.String())
		}
	}

	if runtime.GOOS != "windows" {
		// 0644 token must fail doctor.
		if err := os.Chmod(filepath.Join(filepath.Dir(cfgPath), "node.token"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if err := runDoctor(context.Background(), []string{"--config", cfgPath}, &stdout, &stderr); !errors.Is(err, errDoctorFailed) {
			t.Fatalf("doctor with 0644 token err = %v, want errDoctorFailed\n%s", err, stdout.String())
		}
		if !strings.Contains(stdout.String(), "[FAIL] device_token_mode") {
			t.Fatalf("doctor output missing token mode failure:\n%s", stdout.String())
		}
		if err := os.Chmod(filepath.Join(filepath.Dir(cfgPath), "node.token"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Restore-state quarantine must fail closed without telling users to delete it.
	if err := os.MkdirAll(restoreStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(restoreStateDir, "bad.tmp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := runDoctor(context.Background(), []string{"--config", cfgPath}, &stdout, &stderr); !errors.Is(err, errDoctorFailed) {
		t.Fatalf("doctor with restore quarantine err = %v, want errDoctorFailed", err)
	}
	if !strings.Contains(stdout.String(), "[FAIL] restore_state") || !strings.Contains(stdout.String(), "quarantined") {
		t.Fatalf("doctor output missing quarantine failure:\n%s", stdout.String())
	}
}

func TestRunStatusQueriesUnixLocalService(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket status transport test (Windows uses Named Pipes)")
	}
	isolateNodeConfigEnv(t)
	dir := t.TempDir()
	socket := filepath.Join(dir, "node.sock")
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	localToken := "local-service-secret-token"
	if err := os.WriteFile(filepath.Join(stateDir, "local-service-daemon.token"), []byte(localToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+localToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"node_id":"node-a","version":"1.0","protocol":"v1","state":"discovering","started_at":"2026-01-01T00:00:00Z","uptime_seconds":5,"max_sessions":4,"active_sessions":0,"sessions":[]}`))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	cfgPath := filepath.Join(dir, "node.json")
	cfg := &NodeConfigFile{
		HubURL:      setupStrPtr("http://127.0.0.1:7443"),
		WorkspaceID: setupStrPtr(uuid.NewString()),
		Daemon:      setupBoolPtr(true),
		MaxSessions: setupIntPtr(4),
		StateDir:    setupStrPtr(stateDir),
		Socket:      setupStrPtr(socket),
	}
	if err := saveNodeConfigFile(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := runStatus(context.Background(), []string{"--config", cfgPath, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("runStatus: %v\n%s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), localToken) {
		t.Fatalf("status JSON leaked local token: %s", stdout.String())
	}
	var report statusReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode status report: %v\n%s", err, stdout.String())
	}
	if report.Mode != "daemon" || report.Status["state"] != "discovering" || mapInt(report.Status, "max_sessions") != 4 {
		t.Fatalf("status report = %+v", report)
	}
	stdout.Reset()
	if err := runStatus(context.Background(), []string{"--config", cfgPath}, &stdout, &stderr); err != nil {
		t.Fatalf("runStatus text: %v", err)
	}
	if !strings.Contains(stdout.String(), "Mode:         daemon") || !strings.Contains(stdout.String(), "State:        discovering") || !strings.Contains(stdout.String(), "Session cap:  0 active / max 4") {
		t.Fatalf("status text output unexpected:\n%s", stdout.String())
	}
	// Daemon-scoped local token path helper stays consistent with runtime.
	deviceID := uuid.NewString()
	scoped := nodelocal.DaemonTokenPath(stateDir, deviceID)
	if !strings.Contains(scoped, "local-service-daemon-") {
		t.Fatalf("scoped token path = %q", scoped)
	}
}

func TestRunWithIOHelpAndMissingConfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runWithIO(context.Background(), []string{"--help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("--help exit = %d", code)
	}
	if !strings.Contains(stdout.String(), "agent-node setup") || !strings.Contains(stdout.String(), "agent-node doctor") {
		t.Fatalf("help output missing subcommands:\n%s", stdout.String())
	}
	isolateNodeConfigEnv(t)
	stdout.Reset()
	stderr.Reset()
	if code := runWithIO(context.Background(), nil, &stdout, &stderr); code == 0 {
		t.Fatalf("runtime with no args/config unexpectedly succeeded")
	}
	if !strings.Contains(stderr.String(), "agent-node setup") {
		t.Fatalf("missing setup hint:\n%s", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runWithIO(context.Background(), []string{"status", "--json"}, &stdout, &stderr); code == 0 {
		t.Fatalf("status without config unexpectedly succeeded")
	}
	stdout.Reset()
	stderr.Reset()
	if code := runWithIO(context.Background(), []string{"statu"}, &stdout, &stderr); code != 2 {
		t.Fatalf("typoed subcommand exit = %d, want 2\nstderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `unknown subcommand "statu"`) {
		t.Fatalf("missing unknown subcommand error:\n%s", stderr.String())
	}
	if _, err := LoadConfig([]string{"statu"}, &stderr); err == nil || !strings.Contains(err.Error(), "unexpected arguments") {
		t.Fatalf("LoadConfig unexpected arg err = %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	cfgPath, _, _, _, _, _ := newDoctorTestEnv(t)
	if code := runWithIO(context.Background(), []string{"doctor", "--config", cfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("runWithIO doctor exit = %d\nstderr=%s", code, stderr.String())
	}
	warns := strings.Count(stdout.String(), "[WARN] ")
	wantSummary := fmt.Sprintf("doctor: passed with %d warning(s)", warns)
	if warns < 1 || !strings.Contains(stdout.String(), "[WARN] device_token_expiry:") || !strings.Contains(stdout.String(), wantSummary) {
		t.Fatalf("expected %q and device_token_expiry warning, got:\n%s", wantSummary, stdout.String())
	}
}
