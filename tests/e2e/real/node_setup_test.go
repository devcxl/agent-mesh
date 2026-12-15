package real_e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

func nodeTestEnv(h *harness, extra map[string]string) map[string]string {
	env := map[string]string{
		"HOME":            h.tempDir,
		"TMPDIR":          h.tempDir,
		"XDG_CONFIG_HOME": filepath.Join(h.tempDir, "xdg-config"),
		"XDG_CACHE_HOME":  filepath.Join(h.tempDir, "xdg-cache"),
		"XDG_RUNTIME_DIR": filepath.Join(h.tempDir, "xdg-runtime"),
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func (h *harness) runNodeCommand(timeout time.Duration, stdin string, env map[string]string, args ...string) (cliResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin("agent-node"), args...)
	cmd.Dir = h.repoRoot
	cmd.Env = cleanEnv(env)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return cliResult{stdout: []byte(stdout.String()), stderr: []byte(stderr.String())}, err
}

type setupNodeConfigFile struct {
	HubURL           string         `json:"hub_url"`
	PublicHubURL     string         `json:"public_hub_url"`
	TokenFile        string         `json:"token_file"`
	WorkspaceID      string         `json:"workspace_id"`
	DeviceID         string         `json:"device_id"`
	Daemon           bool           `json:"daemon"`
	MaxSessions      int            `json:"max_sessions"`
	StateDir         string         `json:"state_dir"`
	Socket           string         `json:"socket"`
	WGEnabled        *bool          `json:"wg_enabled"`
	WGPrivateKeyFile string         `json:"wg_private_key_file"`
	WGHubPublicKey   string         `json:"wg_hub_public_key"`
	WGHubEndpoint    string         `json:"wg_hub_endpoint"`
	WGAssignedIP     string         `json:"wg_assigned_ip"`
	WGMeshCIDR       string         `json:"wg_mesh_cidr"`
	FallbackURL      string         `json:"fallback_url"`
	FallbackPath     string         `json:"fallback_path"`
	TokenExpiresAt   string         `json:"token_expires_at"`
	Worktrees        []setupNodeWT  `json:"worktrees"`
	Raw              map[string]any `json:"-"`
}

type setupNodeWT struct {
	ID            string `json:"id"`
	Path          string `json:"path"`
	Name          string `json:"name"`
	Branch        string `json:"branch"`
	BaseBranch    string `json:"base_branch"`
	BaseCommitSHA string `json:"base_commit_sha"`
}

func readSetupNodeConfig(t *testing.T, path string) (setupNodeConfigFile, string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read setup config: %v", err)
	}
	var cfg setupNodeConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse setup config: %v", err)
	}
	if err := json.Unmarshal(data, &cfg.Raw); err != nil {
		t.Fatalf("parse raw setup config: %v", err)
	}
	return cfg, string(data)
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode = %04o, want %04o", path, info.Mode().Perm(), want)
	}
}

func assertNoSecretsInOutput(t *testing.T, label string, data []byte, secrets ...string) {
	t.Helper()
	text := string(data)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked a secret value", label)
		}
	}
}

func assertSetupConfigHasNoSecrets(t *testing.T, raw string, secrets ...string) {
	t.Helper()
	for _, key := range []string{`"token":`, `"password":`, `"session_token":`, `"enrollment_token":`, `"wg_private_key":`, `"private_key":`} {
		if strings.Contains(raw, key) {
			t.Fatalf("config contains forbidden key %s: %s", key, raw)
		}
	}
	assertNoSecretsInOutput(t, "config", []byte(raw), secrets...)
}

func (f *e2eFixture) queueTaskSessionFor(t *testing.T, deviceID, worktreeID, title, description string) (taskID, sessionID string) {
	t.Helper()
	ctx := context.Background()
	resp, err := f.clients.board.CreateTask(ctx, connect.NewRequest(&taskv1.CreateTaskRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		ColumnId:          firstColumnID(t, f.clients, f.boot.WorkspaceID),
		Title:             title,
		Description:       description,
		AssigneeAgentId:   f.agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: deviceID,
		IdempotencyKey:    "real-e2e-setup-task-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateTask for setup device: %v", err)
	}
	taskID = resp.Msg.GetTask().GetId()
	devUUID := uuid.MustParse(deviceID)
	if _, err := f.h.adminPool.Exec(ctx, `UPDATE devices SET status = 'offline' WHERE id = $1`, devUUID); err != nil {
		t.Fatalf("mark setup device offline: %v", err)
	}
	started, err := f.clients.board.StartTaskSession(ctx, connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		TaskId:            taskID,
		AgentId:           f.agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: deviceID,
		IdempotencyKey:    "real-e2e-setup-start-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession for setup device: %v", err)
	}
	if !started.Msg.GetQueued() {
		t.Fatalf("expected setup task session queued while device offline, got %+v", started.Msg)
	}
	if _, err := f.h.adminPool.Exec(ctx, `UPDATE devices SET status = 'online' WHERE id = $1`, devUUID); err != nil {
		t.Fatalf("mark setup device online: %v", err)
	}
	return taskID, started.Msg.GetSessionId()
}

func (f *e2eFixture) startSetupDaemon(t *testing.T, name, cfgPath string) *managedProcess {
	t.Helper()
	env := cleanEnv(nodeTestEnv(f.h, nil))
	proc := f.h.startProcessWithBinary(name, "agent-node", env, "--config", cfgPath)
	t.Cleanup(func() {
		if proc.waited {
			return
		}
		if err := proc.stop(os.Interrupt, 10*time.Second); err != nil {
			t.Logf("stop %s during cleanup: %v", name, err)
		}
	})
	return proc
}

func testNodeSetupInteractive(t *testing.T, f *e2eFixture) {
	repo, baseSHA := newGitRepo(t, f.h.tempDir, "setup-interactive-repo")
	canonicalRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(f.h.tempDir, "setup-interactive")
	cfgPath := filepath.Join(cfgDir, "node.json")
	fp := "real-e2e-setup-interactive-" + uuid.NewString()
	res, runErr := f.h.runNodeCommand(90*time.Second, f.ownerPassword+"\n", nodeTestEnv(f.h, nil),
		"setup",
		"--hub", f.publicURL,
		"--internal-url", f.hubURL,
		"--email", f.ownerEmail,
		"--workspace", f.boot.WorkspaceID,
		"--worktree", repo,
		"--config", cfgPath,
		"--name", "real-e2e-setup-interactive",
		"--fingerprint", fp,
		"--no-run",
	)
	if runErr != nil {
		t.Fatalf("agent-node setup failed: %v\nstdout=%s\nstderr=%s", runErr,
			redact(string(res.stdout), f.h.secretTaint), redact(string(res.stderr), f.h.secretTaint))
	}
	if !strings.Contains(string(res.stderr), "loopback Hub") {
		t.Fatalf("expected loopback plaintext warning, stderr=%s", res.stderr)
	}
	cfg, configRaw := readSetupNodeConfig(t, cfgPath)
	tokenRaw, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		t.Fatalf("read setup token file: %v", err)
	}
	sessionToken := strings.TrimSpace(string(tokenRaw))
	keyRaw, err := os.ReadFile(cfg.WGPrivateKeyFile)
	if err != nil {
		t.Fatalf("read setup key file: %v", err)
	}
	privateKey := strings.TrimSpace(string(keyRaw))
	if sessionToken == "" || privateKey == "" {
		t.Fatal("setup token/key files are empty")
	}
	f.h.secretTaint = append(f.h.secretTaint, sessionToken, privateKey)
	if cfg.TokenFile != filepath.Join(cfgDir, "node.token") || cfg.WGPrivateKeyFile != filepath.Join(cfgDir, "node.key") {
		t.Fatalf("config token/key paths = %q/%q", cfg.TokenFile, cfg.WGPrivateKeyFile)
	}
	if cfg.HubURL != f.hubURL || cfg.PublicHubURL != f.publicURL || cfg.WorkspaceID != f.boot.WorkspaceID {
		t.Fatalf("config hub/public/workspace = %q/%q/%q", cfg.HubURL, cfg.PublicHubURL, cfg.WorkspaceID)
	}
	if !cfg.Daemon || cfg.MaxSessions != 4 {
		t.Fatalf("config daemon/max_sessions = %v/%d", cfg.Daemon, cfg.MaxSessions)
	}
	if cfg.WGEnabled == nil || *cfg.WGEnabled {
		t.Fatalf("loopback setup should not enable WireGuard: %+v", cfg.WGEnabled)
	}
	if _, err := uuid.Parse(cfg.DeviceID); err != nil {
		t.Fatalf("invalid device id %q: %v", cfg.DeviceID, err)
	}
	if len(cfg.Worktrees) != 1 || cfg.Worktrees[0].Path != canonicalRepo || cfg.Worktrees[0].Branch != "main" || cfg.Worktrees[0].BaseBranch != "main" || cfg.Worktrees[0].BaseCommitSHA != baseSHA {
		t.Fatalf("config worktrees = %+v", cfg.Worktrees)
	}
	if cfg.TokenExpiresAt == "" {
		t.Fatal("config token_expires_at missing")
	}
	for _, path := range []string{cfgPath, cfg.TokenFile, cfg.WGPrivateKeyFile} {
		assertFileMode(t, path, 0o600)
	}
	assertFileMode(t, cfgDir, 0o700)
	assertSetupConfigHasNoSecrets(t, configRaw, f.ownerPassword, sessionToken, privateKey)
	assertNoSecretsInOutput(t, "setup stdout", res.stdout, f.ownerPassword, sessionToken, privateKey)
	assertNoSecretsInOutput(t, "setup stderr", res.stderr, f.ownerPassword, sessionToken, privateKey)
	if strings.Contains(string(res.stdout)+string(res.stderr), "Token:") && strings.Contains(string(res.stdout)+string(res.stderr), sessionToken) {
		t.Fatal("setup printed session token")
	}

	// Real DB proof: device joined, enrollment token consumed, worktree registered.
	var (
		devFingerprint string
		wgPubKey       string
		usedTokens     int
	)
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT device_fingerprint, wg_public_key FROM devices WHERE id = $1`, cfg.DeviceID,
	).Scan(&devFingerprint, &wgPubKey); err != nil {
		t.Fatalf("query setup device: %v", err)
	}
	if devFingerprint != fp || wgPubKey == "" {
		t.Fatalf("setup device fingerprint=%q wg_pub=%q", devFingerprint, wgPubKey)
	}
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*) FROM enrollment_tokens WHERE used_by_device_id = $1`, cfg.DeviceID,
	).Scan(&usedTokens); err != nil {
		t.Fatalf("query consumed enrollment tokens: %v", err)
	}
	if usedTokens < 1 {
		t.Fatalf("enrollment token was not consumed by setup device (count=%d)", usedTokens)
	}
	var (
		wtID, wtPath, wtBranch, wtBase, wtSHA string
		wtDevice, wtWorkspace                 string
		wtIsMain                              bool
	)
	if err := f.h.adminPool.QueryRow(context.Background(), `
		SELECT id::text, local_path, device_id::text, workspace_id::text,
		       branch_name, base_branch, base_commit_sha, is_main
		FROM worktrees WHERE id = $1`, cfg.Worktrees[0].ID,
	).Scan(&wtID, &wtPath, &wtDevice, &wtWorkspace, &wtBranch, &wtBase, &wtSHA, &wtIsMain); err != nil {
		t.Fatalf("query setup worktree: %v", err)
	}
	if wtPath != canonicalRepo || wtDevice != cfg.DeviceID || wtWorkspace != f.boot.WorkspaceID ||
		wtBranch != "main" || wtBase != "main" || wtSHA != baseSHA || !wtIsMain {
		t.Fatalf("worktree row = id=%s path=%s device=%s ws=%s branch=%s base=%s sha=%s main=%v",
			wtID, wtPath, wtDevice, wtWorkspace, wtBranch, wtBase, wtSHA, wtIsMain)
	}

	// Start the daemon using ONLY --config and prove it discovers/executes a queued task.
	_, sessionID := f.queueTaskSessionFor(t, cfg.DeviceID, cfg.Worktrees[0].ID, "Setup interactive task", realE2EPrompt)
	daemon := f.startSetupDaemon(t, "agent-node-setup-interactive-daemon", cfgPath)
	waitForAssistantCount(t, f, sessionID, 1)
	state := f.h.readSessionState(sessionID, cfg.Worktrees[0].ID)
	assertWaitingInput(t, state)
	messages := listMessages(t, f.clients.hub, sessionID)
	if len(messages) != 2 || messageText(messages[1]) != realE2EReply {
		t.Fatalf("setup daemon turn messages = %s", messageSummary(messages))
	}

	// agent-node status reads config/token/socket and the local /v1/status UDS.
	statusRes, statusErr := f.h.runNodeCommand(30*time.Second, "", nodeTestEnv(f.h, nil), "status", "--config", cfgPath, "--json")
	if statusErr != nil {
		t.Fatalf("agent-node status failed: %v\nstdout=%s\nstderr=%s", statusErr, statusRes.stdout, statusRes.stderr)
	}
	assertNoSecretsInOutput(t, "status output", append(statusRes.stdout, statusRes.stderr...), sessionToken, privateKey, f.ownerPassword)
	var statusReport struct {
		Mode   string         `json:"mode"`
		Socket string         `json:"socket"`
		Status map[string]any `json:"status"`
	}
	if err := json.Unmarshal(statusRes.stdout, &statusReport); err != nil {
		t.Fatalf("parse status JSON: %v\n%s", err, statusRes.stdout)
	}
	if statusReport.Mode != "daemon" || statusReport.Status["state"] == nil {
		t.Fatalf("status report = %+v", statusReport)
	}
	if max, _ := statusReport.Status["max_sessions"].(float64); int(max) != 4 {
		t.Fatalf("status max_sessions = %v, want 4", statusReport.Status["max_sessions"])
	}
	if statusReport.Socket == "" {
		t.Fatal("status report has empty socket")
	}
	plainRes, plainErr := f.h.runNodeCommand(30*time.Second, "", nodeTestEnv(f.h, nil), "status", "--config", cfgPath)
	if plainErr != nil {
		t.Fatalf("agent-node status text failed: %v\n%s", plainErr, plainRes.stderr)
	}
	if !strings.Contains(string(plainRes.stdout), "Mode:         daemon") || !strings.Contains(string(plainRes.stdout), "State:") {
		t.Fatalf("status text output unexpected:\n%s", plainRes.stdout)
	}
	assertNoSecretsInOutput(t, "status text output", plainRes.stdout, sessionToken, privateKey)
	if err := daemon.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("setup daemon did not exit cleanly: %v\n%s", err, f.h.logTail(daemon.name))
	}
	logPath := f.h.logs[daemon.name]
	if logData, err := os.ReadFile(logPath); err == nil {
		assertNoSecretsInOutput(t, "daemon log", logData, sessionToken, privateKey, f.ownerPassword)
	}
	assertRepoUnchanged(t, canonicalRepo, baseSHA)
}

func testNodeSetupEnrollTokenAndIdempotentReuse(t *testing.T, f *e2eFixture) {
	repoA, baseA := newGitRepo(t, f.h.tempDir, "setup-enroll-repo-a")
	canonicalA, _ := filepath.EvalSymlinks(repoA)
	repoB, baseB := newGitRepo(t, f.h.tempDir, "setup-enroll-repo-b")
	canonicalB, _ := filepath.EvalSymlinks(repoB)
	enrollToken := f.h.createEnrollmentToken(filepath.Join(f.h.tempDir, "cli.json"), f.publicURL, f.ownerCfg, f.boot.WorkspaceID)
	cfgDir := filepath.Join(f.h.tempDir, "setup-enroll")
	cfgPath := filepath.Join(cfgDir, "node.json")
	fp := "real-e2e-setup-enroll-" + uuid.NewString()
	res, runErr := f.h.runNodeCommand(90*time.Second, "", nodeTestEnv(f.h, nil),
		"setup",
		"--hub", f.publicURL,
		"--internal-url", f.hubURL,
		"--enroll-token", enrollToken,
		"--workspace", f.boot.WorkspaceID,
		"--worktree", repoA,
		"--config", cfgPath,
		"--name", "real-e2e-setup-enroll",
		"--fingerprint", fp,
		"--no-run",
	)
	if runErr != nil {
		t.Fatalf("non-interactive setup --enroll-token failed: %v\nstdout=%s\nstderr=%s", runErr,
			redact(string(res.stdout), f.h.secretTaint), redact(string(res.stderr), f.h.secretTaint))
	}
	cfg, configRaw := readSetupNodeConfig(t, cfgPath)
	tokenRaw, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	sessionToken := strings.TrimSpace(string(tokenRaw))
	keyRaw, err := os.ReadFile(cfg.WGPrivateKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := strings.TrimSpace(string(keyRaw))
	f.h.secretTaint = append(f.h.secretTaint, sessionToken, privateKey)
	assertFileMode(t, cfgPath, 0o600)
	assertFileMode(t, cfg.TokenFile, 0o600)
	assertFileMode(t, cfg.WGPrivateKeyFile, 0o600)
	assertSetupConfigHasNoSecrets(t, configRaw, enrollToken, sessionToken, privateKey)
	assertNoSecretsInOutput(t, "enroll setup output", append(res.stdout, res.stderr...), enrollToken, sessionToken, privateKey)
	if len(cfg.Worktrees) != 1 || cfg.Worktrees[0].Path != canonicalA || cfg.Worktrees[0].BaseCommitSHA != baseA {
		t.Fatalf("worktree metadata = %+v", cfg.Worktrees)
	}

	// Enrollment token consumed + device/worktree present in DB.
	var usedTokens int
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*) FROM enrollment_tokens WHERE used_by_device_id = $1`, cfg.DeviceID,
	).Scan(&usedTokens); err != nil {
		t.Fatalf("query consumed enrollment token: %v", err)
	}
	if usedTokens < 1 {
		t.Fatal("non-interactive setup did not consume enrollment token")
	}

	doctorRes, doctorErr := f.h.runNodeCommand(60*time.Second, "", nodeTestEnv(f.h, nil), "doctor", "--config", cfgPath, "--json")
	if doctorErr != nil {
		t.Fatalf("agent-node doctor failed: %v\nstdout=%s\nstderr=%s", doctorErr, doctorRes.stdout, doctorRes.stderr)
	}
	assertNoSecretsInOutput(t, "doctor output", append(doctorRes.stdout, doctorRes.stderr...), enrollToken, sessionToken, privateKey, f.ownerPassword)
	var doctorReport struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(doctorRes.stdout, &doctorReport); err != nil {
		t.Fatalf("parse doctor JSON: %v\n%s", err, doctorRes.stdout)
	}
	if !doctorReport.OK {
		t.Fatalf("doctor reported failures: %s", doctorRes.stdout)
	}
	for _, check := range doctorReport.Checks {
		if check.Status == "fail" {
			t.Fatalf("doctor check %s failed: %s", check.Name, check.Detail)
		}
	}

	// Daemon from generated config executes a queued task.
	_, sessionID := f.queueTaskSessionFor(t, cfg.DeviceID, cfg.Worktrees[0].ID, "Setup enroll task", realE2EPrompt)
	daemon := f.startSetupDaemon(t, "agent-node-setup-enroll-daemon", cfgPath)
	waitForAssistantCount(t, f, sessionID, 1)
	assertWaitingInput(t, f.h.readSessionState(sessionID, cfg.Worktrees[0].ID))
	messages := listMessages(t, f.clients.hub, sessionID)
	if len(messages) != 2 || messageText(messages[1]) != realE2EReply {
		t.Fatalf("setup enroll daemon messages = %s", messageSummary(messages))
	}
	if err := daemon.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("setup enroll daemon did not exit cleanly: %v\n%s", err, f.h.logTail(daemon.name))
	}

	// Idempotent re-run: no --enroll-token, no stdin. Must reuse the existing
	// device token without creating a new device or bumping auth_token_version.
	var (
		deviceCountBefore int
		authVersionBefore int
	)
	if err := f.h.adminPool.QueryRow(context.Background(), `SELECT count(*) FROM devices`).Scan(&deviceCountBefore); err != nil {
		t.Fatal(err)
	}
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT auth_token_version FROM devices WHERE id = $1`, cfg.DeviceID,
	).Scan(&authVersionBefore); err != nil {
		t.Fatal(err)
	}
	rerunRes, rerunErr := f.h.runNodeCommand(90*time.Second, "", nodeTestEnv(f.h, nil),
		"setup",
		"--hub", f.publicURL,
		"--internal-url", f.hubURL,
		"--workspace", f.boot.WorkspaceID,
		"--worktree", repoB,
		"--config", cfgPath,
		"--name", "real-e2e-setup-enroll",
		"--fingerprint", fp,
		"--no-run",
	)
	if rerunErr != nil {
		t.Fatalf("idempotent setup re-run failed: %v\nstdout=%s\nstderr=%s", rerunErr,
			redact(string(rerunRes.stdout), f.h.secretTaint), redact(string(rerunRes.stderr), f.h.secretTaint))
	}
	if strings.Contains(string(rerunRes.stderr), "Hub password") || strings.Contains(string(rerunRes.stdout), "Hub email") {
		t.Fatalf("idempotent re-run prompted for login:\n%s\n%s", rerunRes.stdout, rerunRes.stderr)
	}
	tokenAfter, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(tokenAfter)) != sessionToken {
		t.Fatal("idempotent re-run replaced the existing device token")
	}
	keyAfter, err := os.ReadFile(cfg.WGPrivateKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(keyAfter)) != privateKey {
		t.Fatal("idempotent re-run replaced the existing WireGuard key")
	}
	var (
		deviceCountAfter int
		authVersionAfter int
		worktreeCount    int
	)
	if err := f.h.adminPool.QueryRow(context.Background(), `SELECT count(*) FROM devices`).Scan(&deviceCountAfter); err != nil {
		t.Fatal(err)
	}
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT auth_token_version FROM devices WHERE id = $1`, cfg.DeviceID,
	).Scan(&authVersionAfter); err != nil {
		t.Fatal(err)
	}
	if deviceCountAfter != deviceCountBefore {
		t.Fatalf("idempotent re-run created a device: before=%d after=%d", deviceCountBefore, deviceCountAfter)
	}
	if authVersionAfter != authVersionBefore {
		t.Fatalf("idempotent re-run re-enrolled device: auth_token_version before=%d after=%d", authVersionBefore, authVersionAfter)
	}
	cfg2, configRaw2 := readSetupNodeConfig(t, cfgPath)
	assertFileMode(t, cfgPath, 0o600)
	assertFileMode(t, cfg2.TokenFile, 0o600)
	assertFileMode(t, cfg2.WGPrivateKeyFile, 0o600)
	assertSetupConfigHasNoSecrets(t, configRaw2, enrollToken, sessionToken, privateKey)
	if len(cfg2.Worktrees) != 2 {
		t.Fatalf("re-run worktrees = %+v, want existing + added", cfg2.Worktrees)
	}
	var foundB bool
	for _, wt := range cfg2.Worktrees {
		if wt.Path == canonicalB && wt.BaseCommitSHA == baseB {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("re-run did not add worktree B: %+v", cfg2.Worktrees)
	}
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*) FROM worktrees WHERE device_id = $1 AND status = 'active'`, cfg.DeviceID,
	).Scan(&worktreeCount); err != nil {
		t.Fatal(err)
	}
	if worktreeCount < 2 {
		t.Fatalf("worktree add count = %d, want >= 2", worktreeCount)
	}
	doctorRes2, doctorErr2 := f.h.runNodeCommand(60*time.Second, "", nodeTestEnv(f.h, nil), "doctor", "--config", cfgPath, "--json")
	if doctorErr2 != nil {
		t.Fatalf("doctor after idempotent re-run failed: %v\nstdout=%s\nstderr=%s", doctorErr2, doctorRes2.stdout, doctorRes2.stderr)
	}
}

// ---- remote-style fake Hub for config generation (test 3) ----

type fakeSetupEnrollment struct {
	enrollmentv1connect.UnimplementedEnrollmentServiceHandler
	workspaceID string
	hubPubKey   string
	sessionTok  string
	deviceID    string
	muWGKey     string
}

func (f *fakeSetupEnrollment) JoinMesh(_ context.Context, req *connect.Request[enrollmentv1.JoinMeshRequest]) (*connect.Response[enrollmentv1.JoinMeshResponse], error) {
	f.muWGKey = req.Msg.GetWgPublicKey()
	return connect.NewResponse(&enrollmentv1.JoinMeshResponse{
		DeviceId:       f.deviceID,
		AssignedIp:     "10.66.0.2",
		MeshCidr:       "10.66.0.0/16",
		HubPublicKey:   f.hubPubKey,
		HubEndpoint:    "hub.example.invalid:443",
		SessionToken:   f.sessionTok,
		AclRole:        enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds:   []string{f.workspaceID},
		TokenExpiresAt: timestamppb.New(time.Now().Add(24 * time.Hour)),
	}), nil
}

type fakeSetupHubControl struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	workspaceID string
	deviceID    string
	lastReq     *hubv1.RegisterWorktreeRequest
}

func (f *fakeSetupHubControl) RegisterWorktree(_ context.Context, req *connect.Request[hubv1.RegisterWorktreeRequest]) (*connect.Response[hubv1.RegisterWorktreeResponse], error) {
	f.lastReq = req.Msg
	return connect.NewResponse(&hubv1.RegisterWorktreeResponse{
		Worktree: &hubv1.Worktree{
			Id:            uuid.NewString(),
			WorkspaceId:   f.workspaceID,
			DeviceId:      f.deviceID,
			Name:          req.Msg.GetName(),
			LocalPath:     req.Msg.GetLocalPath(),
			BranchName:    req.Msg.GetBranchName(),
			BaseBranch:    req.Msg.GetBaseBranch(),
			BaseCommitSha: req.Msg.GetBaseCommitSha(),
			IsMain:        req.Msg.GetIsMain(),
			Status:        "active",
		},
		Created: true,
	}), nil
}

func writeTestTLSFiles(t *testing.T, dir string) (caPath string, serverCert tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agent-mesh fake setup CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPath = filepath.Join(dir, "fake-ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "hub.fake.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.2")},
		DNSNames:     []string{"hub.fake.test"},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srvPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})
	cert, err := tls.X509KeyPair(srvPEM, srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return caPath, cert
}

func testNodeSetupRemoteConfig(t *testing.T, f *e2eFixture) {
	workspaceID := f.boot.WorkspaceID
	deviceID := uuid.NewString()
	hubKP, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	// Fake JWT payload (unverified; only written to the 0600 token file).
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, _ := json.Marshal(map[string]any{"exp": time.Now().Add(24 * time.Hour).Unix(), "did": deviceID, "typ": "device"})
	sessionToken := hdr + "." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
	enrollSecret := "fake-enroll-secret-" + uuid.NewString()
	f.h.secretTaint = append(f.h.secretTaint, sessionToken, enrollSecret)

	repo, baseSHA := newGitRepo(t, f.h.tempDir, "setup-remote-repo")
	canonicalRepo, _ := filepath.EvalSymlinks(repo)

	enrollSvc := &fakeSetupEnrollment{
		workspaceID: workspaceID,
		hubPubKey:   hubKP.PublicKey,
		sessionTok:  sessionToken,
		deviceID:    deviceID,
	}
	publicMux := http.NewServeMux()
	enrollPath, enrollHandler := enrollmentv1connect.NewEnrollmentServiceHandler(enrollSvc)
	publicMux.Handle(enrollPath, enrollHandler)
	tlsDir := t.TempDir()
	caPath, cert := writeTestTLSFiles(t, tlsDir)
	// 127.0.0.2 is intentionally not in the exact loopback allowlist
	// (localhost/127.0.0.1/::1), so setup treats it as a remote HTTPS Hub.
	pubLn, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Fatalf("listen fake public TLS hub on 127.0.0.2: %v", err)
	}
	pubSrv := &http.Server{Handler: publicMux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	go func() { _ = pubSrv.ServeTLS(pubLn, "", "") }()
	t.Cleanup(func() { _ = pubSrv.Close() })
	publicURL := "https://" + pubLn.Addr().String()

	hubSvc := &fakeSetupHubControl{workspaceID: workspaceID, deviceID: deviceID}
	internalMux := http.NewServeMux()
	hubPath, hubHandler := hubv1connect.NewHubControlServiceHandler(hubSvc)
	internalMux.Handle(hubPath, hubHandler)
	intLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	intSrv := &http.Server{Handler: internalMux}
	go func() { _ = intSrv.Serve(intLn) }()
	t.Cleanup(func() { _ = intSrv.Close() })
	internalURL := "http://" + intLn.Addr().String()

	// Remote plaintext HTTP must be rejected before any network call.
	badCfgDir := filepath.Join(f.h.tempDir, "setup-remote-bad")
	badRes, badErr := f.h.runNodeCommand(30*time.Second, "", nodeTestEnv(f.h, map[string]string{"SSL_CERT_FILE": caPath}),
		"setup", "--hub", "http://127.0.0.2:443", "--enroll-token", enrollSecret,
		"--workspace", workspaceID, "--worktree", repo, "--config", filepath.Join(badCfgDir, "node.json"), "--no-run")
	if badErr == nil {
		t.Fatalf("remote http setup unexpectedly succeeded: %s", badRes.stdout)
	}
	if !strings.Contains(string(badRes.stderr), "https") {
		t.Fatalf("remote http error did not mention https: %s", badRes.stderr)
	}
	if _, err := os.Stat(filepath.Join(badCfgDir, "node.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected remote http setup left a config: %v", err)
	}

	// Untrusted self-signed remote cert must be rejected by normal TLS verification.
	untrustedCfgDir := filepath.Join(f.h.tempDir, "setup-remote-untrusted")
	untrustedRes, untrustedErr := f.h.runNodeCommand(30*time.Second, "", nodeTestEnv(f.h, nil),
		"setup", "--hub", publicURL, "--internal-url", internalURL, "--enroll-token", enrollSecret,
		"--workspace", workspaceID, "--worktree", repo, "--config", filepath.Join(untrustedCfgDir, "node.json"), "--no-run")
	if untrustedErr == nil {
		t.Fatalf("remote setup accepted an untrusted TLS certificate: %s", untrustedRes.stdout)
	}
	if _, err := os.Stat(filepath.Join(untrustedCfgDir, "node.json")); !os.IsNotExist(err) {
		t.Fatalf("untrusted TLS setup left a config: %v", err)
	}

	cfgDir := filepath.Join(f.h.tempDir, "setup-remote")
	cfgPath := filepath.Join(cfgDir, "node.json")
	res, runErr := f.h.runNodeCommand(90*time.Second, "", nodeTestEnv(f.h, map[string]string{"SSL_CERT_FILE": caPath}),
		"setup",
		"--hub", publicURL,
		"--internal-url", internalURL,
		"--enroll-token", enrollSecret,
		"--workspace", workspaceID,
		"--worktree", repo,
		"--config", cfgPath,
		"--name", "real-e2e-setup-remote",
		"--fingerprint", "real-e2e-setup-remote-"+uuid.NewString(),
		"--no-run",
	)
	if runErr != nil {
		t.Fatalf("remote-style setup failed: %v\nstdout=%s\nstderr=%s", runErr,
			redact(string(res.stdout), f.h.secretTaint), redact(string(res.stderr), f.h.secretTaint))
	}
	cfg, configRaw := readSetupNodeConfig(t, cfgPath)
	tokenRaw, _ := os.ReadFile(cfg.TokenFile)
	keyRaw, _ := os.ReadFile(cfg.WGPrivateKeyFile)
	privateKey := strings.TrimSpace(string(keyRaw))
	f.h.secretTaint = append(f.h.secretTaint, privateKey)
	if cfg.HubURL != internalURL || cfg.PublicHubURL != publicURL {
		t.Fatalf("remote config hub/public = %q/%q", cfg.HubURL, cfg.PublicHubURL)
	}
	if cfg.WGEnabled == nil || !*cfg.WGEnabled {
		t.Fatal("remote config did not enable userspace WireGuard")
	}
	if cfg.WGHubPublicKey != hubKP.PublicKey || cfg.WGHubEndpoint != "hub.example.invalid:443" ||
		cfg.WGAssignedIP != "10.66.0.2" || cfg.WGMeshCIDR != "10.66.0.0/16" {
		t.Fatalf("remote WG fields = pub=%q endpoint=%q ip=%q cidr=%q", cfg.WGHubPublicKey, cfg.WGHubEndpoint, cfg.WGAssignedIP, cfg.WGMeshCIDR)
	}
	if cfg.FallbackURL != publicURL || cfg.FallbackPath != "/v1/node/tunnel" {
		t.Fatalf("remote fallback = %q/%q", cfg.FallbackURL, cfg.FallbackPath)
	}
	if strings.TrimSpace(string(tokenRaw)) != sessionToken {
		t.Fatal("remote setup token file mismatch")
	}
	if publicKey, err := wgclient.PublicKeyFromPrivate(privateKey); err != nil || publicKey != enrollSvc.muWGKey {
		t.Fatalf("WireGuard key file/public mismatch: pub=%q err=%v want=%q", publicKey, err, enrollSvc.muWGKey)
	}
	if len(cfg.Worktrees) != 1 || cfg.Worktrees[0].Path != canonicalRepo || cfg.Worktrees[0].BaseCommitSHA != baseSHA {
		t.Fatalf("remote worktree metadata = %+v", cfg.Worktrees)
	}
	if hubSvc.lastReq == nil || hubSvc.lastReq.GetLocalPath() != canonicalRepo || hubSvc.lastReq.GetBranchName() != "main" {
		t.Fatalf("fake internal RegisterWorktree request = %+v", hubSvc.lastReq)
	}
	assertFileMode(t, cfgPath, 0o600)
	assertFileMode(t, cfg.TokenFile, 0o600)
	assertFileMode(t, cfg.WGPrivateKeyFile, 0o600)
	assertSetupConfigHasNoSecrets(t, configRaw, enrollSecret, sessionToken, privateKey)
	assertNoSecretsInOutput(t, "remote setup output", append(res.stdout, res.stderr...), enrollSecret, sessionToken, privateKey)
}

func testNodeSetupSystemNoRun(t *testing.T, f *e2eFixture) {
	repo, baseSHA := newGitRepo(t, f.h.tempDir, "setup-system-repo")
	canonicalRepo, _ := filepath.EvalSymlinks(repo)
	root := t.TempDir()
	cur, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}
	expectedUser := cur.Username
	expectedGroup := cur.Username
	if g, gerr := user.LookupGroupId(cur.Gid); gerr == nil && g.Name != "" {
		expectedGroup = g.Name
	}
	if cur.Username == "root" {
		expectedUser = "agent-mesh-node"
		expectedGroup = "agent-mesh-node"
	}
	env := nodeTestEnv(f.h, map[string]string{"SUDO_USER": cur.Username})
	res, runErr := f.h.runNodeCommand(90*time.Second, f.ownerPassword+"\n", env,
		"setup",
		"--hub", f.publicURL,
		"--internal-url", f.hubURL,
		"--email", f.ownerEmail,
		"--workspace", f.boot.WorkspaceID,
		"--worktree", repo,
		"--name", "real-e2e-setup-system",
		"--fingerprint", "real-e2e-setup-system-"+uuid.NewString(),
		"--system", "--no-run", "--system-root", root,
	)
	if runErr != nil {
		t.Fatalf("system --no-run setup failed: %v\nstdout=%s\nstderr=%s", runErr,
			redact(string(res.stdout), f.h.secretTaint), redact(string(res.stderr), f.h.secretTaint))
	}
	// --config was passed explicitly; ensure the config used system paths under
	// the disposable root and did not touch the host.
	cfgPath := filepath.Join(root, "etc", "agent-node", "node.json")
	cfg, configRaw := readSetupNodeConfig(t, cfgPath)
	tokenRaw, _ := os.ReadFile(cfg.TokenFile)
	keyRaw, _ := os.ReadFile(cfg.WGPrivateKeyFile)
	sessionToken := strings.TrimSpace(string(tokenRaw))
	privateKey := strings.TrimSpace(string(keyRaw))
	f.h.secretTaint = append(f.h.secretTaint, sessionToken, privateKey)
	if cfg.TokenFile != "/etc/agent-node/node.token" || cfg.WGPrivateKeyFile != "/etc/agent-node/node.key" {
		t.Fatalf("system config logical token/key paths = %q/%q", cfg.TokenFile, cfg.WGPrivateKeyFile)
	}
	if cfg.StateDir != "/var/lib/agent-node" || cfg.Socket != "/run/agent-node/agent-node.sock" {
		t.Fatalf("system config state/socket = %q/%q", cfg.StateDir, cfg.Socket)
	}
	if !cfg.Daemon || cfg.MaxSessions != 4 || cfg.HubURL != f.hubURL || cfg.WorkspaceID != f.boot.WorkspaceID {
		t.Fatalf("system config = %+v", cfg)
	}
	if len(cfg.Worktrees) != 1 || cfg.Worktrees[0].Path != canonicalRepo || cfg.Worktrees[0].BaseCommitSHA != baseSHA {
		t.Fatalf("system worktree metadata = %+v", cfg.Worktrees)
	}
	assertFileMode(t, cfgPath, 0o600)
	assertFileMode(t, filepath.Join(root, "etc", "agent-node", "node.token"), 0o600)
	assertFileMode(t, filepath.Join(root, "etc", "agent-node", "node.key"), 0o600)
	assertFileMode(t, filepath.Join(root, "etc", "agent-node"), 0o750)
	assertFileMode(t, filepath.Join(root, "var", "lib", "agent-node"), 0o700)
	assertFileMode(t, filepath.Join(root, "run", "agent-node"), 0o700)
	unitPath := filepath.Join(root, "etc", "systemd", "system", "agent-node.service")
	assertFileMode(t, unitPath, 0o644)
	assertFileMode(t, filepath.Join(root, "usr", "local", "bin", "agent-node"), 0o755)
	unitRaw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	unit := string(unitRaw)
	for _, want := range []string{
		"User=" + expectedUser + "\n",
		"Group=" + expectedGroup + "\n",
		"ExecStart=/usr/local/bin/agent-node --config /etc/agent-node/node.json\n",
		"ProtectSystem=strict\n",
		"ProtectHome=true\n",
		"NoNewPrivileges=true\n",
		"PrivateTmp=true\n",
		"CapabilityBoundingSet=\n",
		"ReadWritePaths=",
		"/var/lib/agent-node",
		"/run/agent-node",
		canonicalRepo,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("system unit missing %q:\n%s", want, unit)
		}
	}
	if !strings.Contains(string(res.stdout), "Service not started (--no-run).") || !strings.Contains(string(res.stdout), "skipped systemctl") {
		t.Fatalf("system no-run output unexpected:\n%s", res.stdout)
	}
	assertNoSecretsInOutput(t, "system output", append(res.stdout, res.stderr...), f.ownerPassword, sessionToken, privateKey)
	assertSetupConfigHasNoSecrets(t, configRaw, f.ownerPassword, sessionToken, privateKey)
	// No daemon/socket started by --no-run.
	if _, err := os.Stat(filepath.Join(root, "run", "agent-node", "agent-node.sock")); !os.IsNotExist(err) {
		t.Fatalf("--no-run created a live socket: %v", err)
	}
	// Optional systemd-analyze verification when tooling is available.
	if bin, err := exec.LookPath("systemd-analyze"); err == nil {
		verifyCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(verifyCtx, bin, "verify", "--root="+root, "/etc/systemd/system/agent-node.service")
		out, verifyErr := cmd.CombinedOutput()
		cancel()
		if verifyErr != nil {
			// Some minimal environments lack the systemd unit search paths
			// needed by verify --root; record it without weakening the core test.
			t.Logf("systemd-analyze verify (optional) failed: %v\n%s", verifyErr, out)
		}
	}
}
