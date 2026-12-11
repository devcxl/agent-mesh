package real_e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

func TestRealBinariesEndToEnd(t *testing.T) {
	h := newHarness(t)

	// 1. Fresh database, migrations, and the NOSUPERUSER NOBYPASSRLS runtime role.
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
	bootstrap := h.bootstrapOwner(cfgPath, ownerEmail, ownerPassword)

	// 4. Provision the model catalog and default agent the session will use.
	agentID, modelID := h.seedModelAndAgent(bootstrap.WorkspaceID, stub.URL())

	// 5. Start the real Hub on ephemeral loopback ports and wait for /healthz.
	hub := h.startHub()
	hubURL := "http://" + hub.addr
	waitForHTTP(t, hubURL+"/healthz", hub.proc, 60*time.Second)

	// 6. Log in through the CLI, then enroll a real worker device and register
	// a real temporary Git worktree with the device session token.
	h.mustCLI(cfgPath, hubURL,
		"login", "--hub", hubURL,
		"--email", ownerEmail,
		"--password", ownerPassword,
		"--fingerprint", "real-e2e-owner-"+uuid.NewString(),
		"--workspace", bootstrap.WorkspaceID,
	)
	ownerCfg := readCLIConfig(t, cfgPath)
	h.secretTaint = append(h.secretTaint, ownerCfg.AccessToken, ownerCfg.RefreshToken)

	enrollToken := h.createEnrollmentToken(cfgPath, hubURL, ownerCfg, bootstrap.WorkspaceID)
	device := h.joinDevice(cfgPath, hubURL, enrollToken)
	repoDir, baseSHA := newGitRepo(t, h.tempDir)
	worktreeID := h.registerWorktree(cfgPath, hubURL, bootstrap, device, repoDir, baseSHA)

	// 7. Create the task and session through the real TaskBoard service, then
	// seed one user message through the real HubControl service.
	clients := newClients(hubURL, ownerCfg.AccessToken, bootstrap.WorkspaceID)
	taskResp, err := clients.board.CreateTask(context.Background(), connect.NewRequest(&taskv1.CreateTaskRequest{
		WorkspaceId:       bootstrap.WorkspaceID,
		ColumnId:          firstColumnID(t, clients, bootstrap.WorkspaceID),
		Title:             "Real binary E2E task",
		Description:       "created by tests/e2e/real",
		AssigneeAgentId:   agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: device.DeviceID,
		IdempotencyKey:    "real-e2e-create-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Msg.GetTask().GetId()

	startResp, err := clients.board.StartTaskSession(context.Background(), connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:       bootstrap.WorkspaceID,
		TaskId:            taskID,
		AgentId:           agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: device.DeviceID,
		IdempotencyKey:    "real-e2e-start-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if startResp.Msg.GetQueued() {
		t.Fatalf("StartTaskSession queued the session (%s); the test requires an online device", startResp.Msg.GetQueueReason())
	}
	sessionID := startResp.Msg.GetSessionId()
	if sessionID == "" {
		t.Fatal("StartTaskSession returned an empty session_id")
	}
	pushUserPrompt(t, clients.hub, sessionID)

	// 8. Drive the real Node to acquire the lease and complete the turn.
	node := h.startNode(nodeRunArgs{
		name:       "agent-node",
		hubURL:     hubURL,
		workspace:  bootstrap.WorkspaceID,
		sessionID:  sessionID,
		worktreeID: worktreeID,
		repoDir:    repoDir,
		modelID:    modelID,
		token:      device.SessionToken,
		stateDir:   filepath.Join(h.tempDir, "node-state-1"),
		socket:     filepath.Join(h.tempDir, "node-1.sock"),
	})
	if err := node.wait(2 * time.Minute); err != nil {
		t.Fatalf("agent-node turn failed: %v\n%s", err, h.logTail("agent-node"))
	}
	if got := stub.RequestCount(); got != 1 {
		t.Fatalf("model stub saw %d requests, want 1 (stub error: %s)", got, stub.LastError())
	}
	if err := stub.LastError(); err != "" {
		t.Fatalf("model stub rejected the request: %s", err)
	}

	// 9. The final assistant reply, session terminal state, and released lease
	// must all agree.
	final := h.readSessionState(sessionID, worktreeID)
	h.assertCompleted(t, final, sessionID)
	if final.assistantID == nil || final.headMessageID == nil || *final.assistantID != *final.headMessageID {
		t.Fatalf("session head_message_id = %v, want assistant message %v", uuidPtr(final.headMessageID), uuidPtr(final.assistantID))
	}
	if final.assistantBlocks != 1 || final.textContent != realE2EReply {
		t.Fatalf("unexpected assistant blocks: %+v", final)
	}

	// 10. A second Node start on the same completed session must be rejected
	// without adding a message or block.
	second := h.startNode(nodeRunArgs{
		name:       "agent-node-2",
		hubURL:     hubURL,
		workspace:  bootstrap.WorkspaceID,
		sessionID:  sessionID,
		worktreeID: worktreeID,
		repoDir:    repoDir,
		modelID:    modelID,
		token:      device.SessionToken,
		stateDir:   filepath.Join(h.tempDir, "node-state-2"),
		socket:     filepath.Join(h.tempDir, "node-2.sock"),
	})
	if err := second.wait(90 * time.Second); err == nil {
		t.Fatalf("second agent-node start unexpectedly succeeded\n%s", h.logTail("agent-node-2"))
	}
	secondLog := h.logTail("agent-node-2")
	if !strings.Contains(secondLog, "session_terminal") {
		t.Fatalf("second agent-node did not fail on the terminal session:\n%s", secondLog)
	}
	if got := stub.RequestCount(); got != 1 {
		t.Fatalf("restart reached the model again: %d requests, want 1", got)
	}
	afterRestart := h.readSessionState(sessionID, worktreeID)
	if afterRestart.messageCount != final.messageCount ||
		afterRestart.assistantCount != final.assistantCount ||
		afterRestart.blockCount != final.blockCount ||
		afterRestart.textContent != final.textContent {
		t.Fatalf("node restart wrote duplicate data: before=%+v after=%+v", final, afterRestart)
	}
	if afterRestart.status != "completed" || afterRestart.leaseSessionID != nil {
		t.Fatalf("restart changed terminal state: status=%s lease_session=%v", afterRestart.status, afterRestart.leaseSessionID)
	}

	// 11. The worktree is byte-for-byte unchanged: no tool ran, so no edits.
	assertRepoUnchanged(t, repoDir, baseSHA)

	// 12. Hub must drain on its own signal and exit 0.
	if err := hub.proc.stop(os.Interrupt, 45*time.Second); err != nil {
		t.Fatalf("agent-hub did not exit cleanly: %v\n%s", err, h.logTail("agent-hub"))
	}
}
