package real_e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

type bootstrapOutput struct {
	UserID          string
	WorkspaceID     string
	BoardID         string
	EnrollmentToken string
}

func (h *harness) bootstrapOwner(cfgPath, email, password string) bootstrapOutput {
	h.t.Helper()
	out := h.mustCLI(cfgPath, "",
		"bootstrap",
		"--db-url", h.dbAdminDSN,
		"--email", email,
		"--password", password,
		"--display-name", "Real E2E Owner",
		"--workspace-name", "Real E2E Workspace",
		"--json",
	)
	var boot bootstrapOutput
	if err := json.Unmarshal(out, &boot); err != nil {
		h.t.Fatalf("parse bootstrap JSON: %v", err)
	}
	h.secretTaint = append(h.secretTaint, boot.EnrollmentToken)
	if _, err := uuid.Parse(boot.WorkspaceID); err != nil {
		h.t.Fatalf("bootstrap returned invalid workspace id %q: %v", boot.WorkspaceID, err)
	}
	return boot
}

func (h *harness) seedModelAndAgent(workspaceID, modelURL string) (agentID, modelID string) {
	h.t.Helper()
	providerID := uuid.NewString()
	modelID = uuid.NewString()
	agentID = uuid.NewString()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := h.adminPool.Exec(ctx, `
		INSERT INTO model_providers (id, name, provider_type, base_url)
		VALUES ($1, $2, 'openai_compatible', $3)`,
		providerID, "real-e2e-provider-"+providerID[:8], modelURL)
	if err != nil {
		h.t.Fatalf("seed model provider: %v", err)
	}
	_, err = h.adminPool.Exec(ctx, `
		INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m)
		VALUES ($1, $2, $3, 'Real E2E Model', 8192, 2048, '{"tools":true}'::jsonb, '{}'::jsonb)`,
		modelID, providerID, "real-e2e-model-"+modelID[:8])
	if err != nil {
		h.t.Fatalf("seed model: %v", err)
	}
	_, err = h.adminPool.Exec(ctx, `
		INSERT INTO agents (id, workspace_id, name, model_id, is_default)
		VALUES ($1, $2, $3, $4, true)`,
		agentID, workspaceID, "real-e2e-agent-"+agentID[:8], modelID)
	if err != nil {
		h.t.Fatalf("seed agent: %v", err)
	}
	return agentID, modelID
}

type hubProcess struct {
	proc       *managedProcess
	addr       string
	publicAddr string
}

// attachmentQuotaBytes is intentionally small so the attachment subtest can
// prove quota reservation, release on tombstone, and rejection without
// uploading megabytes. It applies to fixture uploads only.
const attachmentQuotaBytes = 500

func (h *harness) startHub() hubProcess {
	h.t.Helper()

	jwtKey := randomHex(h.t, 32)
	kek := randomHex(h.t, 32)
	// A2A tickets are enabled for the admin console subtest: it issues a real
	// delegation over the public listener, then proves ticket material never
	// reaches ListDelegations/GetDelegation.
	a2aTicketKey := randomHex(h.t, 32)
	h.secretTaint = append(h.secretTaint, jwtKey, kek, a2aTicketKey)

	internalAddr := freeAddr(h.t)
	publicAddr := freeAddr(h.t)
	env := cleanEnv(map[string]string{
		"HOME":                                  h.tempDir,
		"TMPDIR":                                h.tempDir,
		"DATABASE_URL":                          h.dbAppDSN,
		"AGENT_MESH_JWT_SIGNING_KEY":            jwtKey,
		"AGENT_MESH_JWT_ISSUER":                 "real-e2e-hub",
		"AGENT_MESH_A2A_TICKET_KEY":             a2aTicketKey,
		"AGENT_MESH_VAULT_KEK":                  kek,
		"AGENT_MESH_VAULT_KEK_VERSION":          "v1",
		"AGENT_MESH_ALLOW_INSECURE_HTTP":        "1",
		"AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH": "1",
		"AGENT_MESH_INTERNAL_ADDR":              internalAddr,
		"AGENT_MESH_PUBLIC_ADDR":                publicAddr,
		"AGENT_MESH_STORAGE_BACKEND":            "local",
		"AGENT_MESH_STORAGE_LOCAL_DIR":          filepath.Join(h.tempDir, "objects"),
		// Presigned local URLs must point at the real public listener so uploads
		// travel over HTTP through the built Hub process.
		"AGENT_MESH_STORAGE_LOCAL_BASE_URL":           "http://" + publicAddr,
		"AGENT_MESH_ATTACHMENT_WORKSPACE_QUOTA_BYTES": "500",
		"AGENT_MESH_REAPER_INTERVAL":                  "1h",
		"AGENT_MESH_QUEUE_DISPATCH_INTERVAL":          "0",
		"AGENT_MESH_MEMORY_EXTRACTOR":                 "deterministic",
		"AGENT_MESH_BLOCK_FLUSH_INTERVAL":             "100ms",
	})
	proc := h.startProcess("agent-hub", env, "serve")
	return hubProcess{proc: proc, addr: internalAddr, publicAddr: publicAddr}
}

func (h *harness) createEnrollmentToken(cfgPath, hubURL string, owner cliConfigFile, workspaceID string) string {
	h.t.Helper()
	out := h.mustCLI(cfgPath, hubURL,
		"node", "token",
		"--hub", hubURL,
		"--config", cfgPath,
		"--token", owner.AccessToken,
		"--workspace", workspaceID,
		"--role", "worker_node",
		"--ttl", "1h",
		"--json",
	)
	var resp enrollmentv1.CreateEnrollmentTokenResponse
	if err := protojson.Unmarshal(out, &resp); err != nil {
		h.t.Fatalf("parse enrollment token JSON: %v", err)
	}
	if resp.GetPlaintextToken() == "" {
		h.t.Fatal("enrollment token response is empty")
	}
	h.secretTaint = append(h.secretTaint, resp.GetPlaintextToken())
	return resp.GetPlaintextToken()
}

type deviceCredentials struct {
	DeviceID     string `json:"device_id"`
	SessionToken string `json:"session_token"`
}

func (h *harness) joinDevice(cfgPath, hubURL, enrollToken string) deviceCredentials {
	h.t.Helper()
	credPath := filepath.Join(h.tempDir, "device.json")
	h.mustCLI(cfgPath, hubURL,
		"node", "join",
		"--hub", hubURL,
		"--config", cfgPath,
		"--enroll-token", enrollToken,
		"--fingerprint", "real-e2e-node-"+uuid.NewString(),
		"--name", "real-e2e-node",
		"--type", "server_node",
		"--wg-public-key", newWGPublicKey(h.t),
		"--token-out", credPath,
	)
	data, err := os.ReadFile(credPath)
	if err != nil {
		h.t.Fatalf("read joined device credentials: %v", err)
	}
	var creds deviceCredentials
	if err := json.Unmarshal(data, &creds); err != nil {
		h.t.Fatalf("parse joined device credentials: %v", err)
	}
	if _, err := uuid.Parse(creds.DeviceID); err != nil {
		h.t.Fatalf("join returned invalid device id %q: %v", creds.DeviceID, err)
	}
	if creds.SessionToken == "" {
		h.t.Fatal("join returned an empty session token")
	}
	h.secretTaint = append(h.secretTaint, creds.SessionToken)
	return creds
}

func (h *harness) registerWorktree(cfgPath, hubURL string, boot bootstrapOutput, device deviceCredentials, repoDir, baseSHA string) string {
	h.t.Helper()
	return h.registerWorktreeNamed(cfgPath, hubURL, boot, device, repoDir, baseSHA, "real-e2e-worktree")
}

func (h *harness) registerWorktreeNamed(cfgPath, hubURL string, boot bootstrapOutput, device deviceCredentials, repoDir, baseSHA, name string) string {
	h.t.Helper()
	out := h.mustCLI(cfgPath, hubURL,
		"worktree", "register",
		"--hub", hubURL,
		"--config", cfgPath,
		"--token", device.SessionToken,
		"--workspace", boot.WorkspaceID,
		"--name", name,
		"--path", repoDir,
		"--branch", "main",
		"--base-branch", "main",
		"--base-sha", baseSHA,
		"--json",
	)
	var resp hubv1.RegisterWorktreeResponse
	if err := protojson.Unmarshal(out, &resp); err != nil {
		h.t.Fatalf("parse worktree register JSON: %v", err)
	}
	if _, err := uuid.Parse(resp.GetWorktree().GetId()); err != nil {
		h.t.Fatalf("register returned invalid worktree id %q: %v", resp.GetWorktree().GetId(), err)
	}
	return resp.GetWorktree().GetId()
}

type cliConfigFile struct {
	HubURL       string `json:"hub_url"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	WorkspaceID  string `json:"workspace_id"`
	DeviceID     string `json:"device_id"`
}

func readCLIConfig(t *testing.T, path string) cliConfigFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read CLI config: %v", err)
	}
	var cfg cliConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse CLI config: %v", err)
	}
	if cfg.AccessToken == "" {
		t.Fatal("CLI config has no access token after login")
	}
	if cfg.WorkspaceID == "" {
		t.Fatal("CLI config has no workspace id after login")
	}
	return cfg
}
