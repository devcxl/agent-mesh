package real_e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// e2eFixture owns the one disposable database, Hub process, built binaries,
// model stub, owner identity, enrolled device, and registered worktree shared by
// every subtest. Subtests create their own tasks/sessions and Node processes so
// one failure cannot strand the Hub.
type e2eFixture struct {
	h             *harness
	stub          *modelStub
	boot          bootstrapOutput
	ownerEmail    string
	ownerPassword string
	ownerCfg      cliConfigFile
	device        deviceCredentials
	repoDir       string
	baseSHA       string
	worktree      string
	repoDir2      string
	baseSHA2      string
	worktree2     string
	hub           hubProcess
	hubURL        string
	publicURL     string
	clients       rpcClients
	agentID       string
	modelID       string
}

func newE2EFixture(t *testing.T) *e2eFixture {
	t.Helper()

	// 1. Fresh database, migrations, and the NOSUPERUSER NOBYPASSRLS runtime role.
	h := newHarness(t)
	h.createDatabase()
	h.migrate()
	h.openAdminPool()
	h.provisionAppRole()

	// 2. Build the exact binaries under test from the current tree.
	h.buildBinaries()

	stub := newModelStub(t)
	cfgPath := filepath.Join(h.tempDir, "cli.json")

	// 3. Real CLI bootstrap: owner, personal workspace, default board.
	ownerEmail := "real-e2e-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.invalid"
	ownerPassword := uuid.NewString()
	h.secretTaint = append(h.secretTaint, ownerPassword)
	boot := h.bootstrapOwner(cfgPath, ownerEmail, ownerPassword)

	// 4. Provision the model catalog and default agent every session will use.
	agentID, modelID := h.seedModelAndAgent(boot.WorkspaceID, stub.URL())

	// 5. Start the real Hub on ephemeral loopback ports and wait for both planes.
	hub := h.startHub()
	hubURL := "http://" + hub.addr
	publicURL := "http://" + hub.publicAddr
	waitForHTTP(t, hubURL+"/healthz", hub.proc, 60*time.Second)
	waitForHTTP(t, publicURL+"/healthz", hub.proc, 30*time.Second)

	// 6. Log in through the CLI, then enroll a real worker device and register
	// a real temporary Git worktree with the device session token.
	h.mustCLI(cfgPath, hubURL,
		"login", "--hub", hubURL,
		"--email", ownerEmail,
		"--password", ownerPassword,
		"--fingerprint", "real-e2e-owner-"+uuid.NewString(),
		"--workspace", boot.WorkspaceID,
	)
	ownerCfg := readCLIConfig(t, cfgPath)
	h.secretTaint = append(h.secretTaint, ownerCfg.AccessToken, ownerCfg.RefreshToken)

	enrollToken := h.createEnrollmentToken(cfgPath, hubURL, ownerCfg, boot.WorkspaceID)
	device := h.joinDevice(cfgPath, hubURL, enrollToken)
	repoDir, baseSHA := newGitRepo(t, h.tempDir, "repo")
	worktreeID := h.registerWorktree(cfgPath, hubURL, boot, device, repoDir, baseSHA)
	repoDir2, baseSHA2 := newGitRepo(t, h.tempDir, "repo2")
	worktreeID2 := h.registerWorktreeNamed(cfgPath, hubURL, boot, device, repoDir2, baseSHA2, "real-e2e-worktree-2")

	return &e2eFixture{
		h:             h,
		stub:          stub,
		boot:          boot,
		ownerEmail:    ownerEmail,
		ownerPassword: ownerPassword,
		ownerCfg:      ownerCfg,
		device:        device,
		repoDir:       repoDir,
		baseSHA:       baseSHA,
		worktree:      worktreeID,
		repoDir2:      repoDir2,
		baseSHA2:      baseSHA2,
		worktree2:     worktreeID2,
		hub:           hub,
		hubURL:        hubURL,
		publicURL:     publicURL,
		clients:       newClients(hubURL, ownerCfg.AccessToken, boot.WorkspaceID),
		agentID:       agentID,
		modelID:       modelID,
	}
}

func (f *e2eFixture) shutdown(t *testing.T) {
	t.Helper()
	if err := f.hub.proc.stop(os.Interrupt, 45*time.Second); err != nil {
		t.Fatalf("agent-hub did not exit cleanly: %v\n%s", err, f.h.logTail("agent-hub"))
	}
}

// newTask creates a real task on the workspace's default board.
func (f *e2eFixture) newTask(t *testing.T, title, description string) string {
	t.Helper()
	return f.newTaskOnWorktree(t, f.worktree, title, description)
}

// newTaskOnWorktree creates a real task bound to a specific worktree.
func (f *e2eFixture) newTaskOnWorktree(t *testing.T, worktreeID, title, description string) string {
	t.Helper()
	resp, err := f.clients.board.CreateTask(context.Background(), connect.NewRequest(&taskv1.CreateTaskRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		ColumnId:          firstColumnID(t, f.clients, f.boot.WorkspaceID),
		Title:             title,
		Description:       description,
		AssigneeAgentId:   f.agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: f.device.DeviceID,
		IdempotencyKey:    "real-e2e-task-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := resp.Msg.GetTask().GetId()
	if _, err := uuid.Parse(taskID); err != nil {
		t.Fatalf("CreateTask returned invalid task id %q: %v", taskID, err)
	}
	return taskID
}

// queueTaskSession creates a task session while the device is offline so the Hub
// records it as queued, then marks the device online again. The daemon must
// discover and claim it without a manual node start.
func (f *e2eFixture) queueTaskSession(t *testing.T, worktreeID, title, description string) (taskID, sessionID string) {
	t.Helper()
	taskID = f.newTaskOnWorktree(t, worktreeID, title, description)
	deviceID := uuid.MustParse(f.device.DeviceID)
	if _, err := f.h.adminPool.Exec(context.Background(),
		`UPDATE devices SET status = 'offline' WHERE id = $1`, deviceID); err != nil {
		t.Fatalf("mark device offline: %v", err)
	}
	resp, err := f.clients.board.StartTaskSession(context.Background(), connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		TaskId:            taskID,
		AgentId:           f.agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: f.device.DeviceID,
		IdempotencyKey:    "real-e2e-start-queued-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession (offline): %v", err)
	}
	if !resp.Msg.GetQueued() {
		t.Fatalf("expected a queued session with the device offline, got %+v", resp.Msg)
	}
	if resp.Msg.GetWorktreeId() != worktreeID || resp.Msg.GetDeviceId() != f.device.DeviceID {
		t.Fatalf("queued start binding worktree/device = %q/%q, want %s/%s",
			resp.Msg.GetWorktreeId(), resp.Msg.GetDeviceId(), worktreeID, f.device.DeviceID)
	}
	if _, err := f.h.adminPool.Exec(context.Background(),
		`UPDATE devices SET status = 'online' WHERE id = $1`, deviceID); err != nil {
		t.Fatalf("mark device online: %v", err)
	}
	return taskID, resp.Msg.GetSessionId()
}

// daemonArgs builds the resident-daemon invocation: no session, worktree,
// workspace or model arguments.
func (f *e2eFixture) daemonArgs(suffix string, maxSessions int) nodeRunArgs {
	return nodeRunArgs{
		name:        "agent-node-daemon-" + suffix,
		hubURL:      f.hubURL,
		token:       f.device.SessionToken,
		stateDir:    filepath.Join(f.h.tempDir, "node-daemon-state-"+suffix),
		socket:      filepath.Join(f.h.tempDir, "node-daemon-"+suffix+".sock"),
		daemon:      true,
		maxSessions: maxSessions,
	}
}

// startSession starts a real TaskBoard session for the task and asserts it was
// not queued, so the returned id is immediately usable by a Node.
func (f *e2eFixture) startSession(t *testing.T, taskID string) string {
	t.Helper()
	resp, err := f.clients.board.StartTaskSession(context.Background(), connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		TaskId:            taskID,
		AgentId:           f.agentID,
		WorktreeId:        f.worktree,
		PreferredDeviceId: f.device.DeviceID,
		IdempotencyKey:    "real-e2e-start-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if resp.Msg.GetQueued() {
		t.Fatalf("StartTaskSession queued the session (%s); the test requires an online device", resp.Msg.GetQueueReason())
	}
	sessionID := resp.Msg.GetSessionId()
	if _, err := uuid.Parse(sessionID); err != nil {
		t.Fatalf("StartTaskSession returned invalid session id %q: %v", sessionID, err)
	}
	if resp.Msg.GetWorktreeId() != f.worktree || resp.Msg.GetDeviceId() != f.device.DeviceID {
		t.Fatalf("start binding worktree/device = %q/%q, want %s/%s",
			resp.Msg.GetWorktreeId(), resp.Msg.GetDeviceId(), f.worktree, f.device.DeviceID)
	}
	return sessionID
}

func (f *e2eFixture) newSession(t *testing.T, title, description string) (taskID, sessionID string) {
	t.Helper()
	taskID = f.newTask(t, title, description)
	return taskID, f.startSession(t, taskID)
}

// nodeArgs builds the standard Node invocation for a session in the shared
// worktree. suffix only differentiates log/state/socket paths.
func (f *e2eFixture) nodeArgs(sessionID, suffix string) nodeRunArgs {
	return nodeRunArgs{
		name:       "agent-node-" + suffix,
		hubURL:     f.hubURL,
		workspace:  f.boot.WorkspaceID,
		sessionID:  sessionID,
		worktreeID: f.worktree,
		repoDir:    f.repoDir,
		modelID:    f.modelID,
		token:      f.device.SessionToken,
		stateDir:   filepath.Join(f.h.tempDir, "node-state-"+suffix),
		socket:     filepath.Join(f.h.tempDir, "node-"+suffix+".sock"),
	}
}

// startNode starts a Node for a subtest and guarantees it is interrupted even
// when an assertion fails before the explicit wait.
func (f *e2eFixture) startNode(t *testing.T, args nodeRunArgs) *managedProcess {
	t.Helper()
	proc := f.h.startNode(args)
	t.Cleanup(func() {
		if proc.waited {
			return
		}
		if err := proc.stop(os.Interrupt, 10*time.Second); err != nil {
			t.Logf("stop %s during subtest cleanup: %v", proc.name, err)
		}
	})
	return proc
}

// listMessages reads the active branch through the real HubControl RPC.
func listMessages(t *testing.T, client hubv1connect.HubControlServiceClient, sessionID string) []*hubv1.SessionMessage {
	t.Helper()
	resp, err := client.ListMessages(context.Background(), connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId: sessionID,
		Limit:     200,
		Direction: hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_FORWARD,
	}))
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	return resp.Msg.GetMessages()
}

// waitFor polls fn until it reports done or the timeout elapses.
func waitFor(t *testing.T, timeout, interval time.Duration, desc string, fn func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := fn()
		if ok && err == nil {
			return
		}
		lastErr = err
		time.Sleep(interval)
	}
	if lastErr != nil {
		t.Fatalf("timed out waiting for %s: %v", desc, lastErr)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func doJSONRequest(t *testing.T, method, url string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("build %s %s request: %v", method, url, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func readAll(t *testing.T, body io.ReadCloser) []byte {
	t.Helper()
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return data
}

func decodeJSON(t *testing.T, data []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(data), err)
	}
}
