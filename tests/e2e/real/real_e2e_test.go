package real_e2e

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// TestRealBinariesEndToEnd proves user-visible features against the built Hub,
// Node, and CLI, a real PostgreSQL/pgvector database, and local fixtures. The
// suite is opt-in (see harness_test.go) and shares one Hub process across
// subtests so the process/binary setup cost is paid once.
func TestRealBinariesEndToEnd(t *testing.T) {
	f := newE2EFixture(t)

	t.Run("no_tool_turn", func(t *testing.T) { testNoToolTurn(t, f) })
	t.Run("single_session_handoff", func(t *testing.T) { testSingleSessionHandoff(t, f) })
	t.Run("attachments", func(t *testing.T) { testAttachments(t, f) })
	t.Run("tagging_policy", func(t *testing.T) { testTaggingPolicy(t, f) })
	t.Run("manual_task_tags", func(t *testing.T) { testManualTaskTags(t, f) })
	t.Run("checkpoints", func(t *testing.T) { testCheckpoints(t, f) })
	runRestoreCapabilitySubtests(t, f)
	t.Run("approval_flow", func(t *testing.T) { testApprovalFlow(t, f) })
	t.Run("approval_modified_execution", func(t *testing.T) { testApprovalModifiedExecution(t, f) })
	t.Run("approval_restart", func(t *testing.T) { testApprovalRestartOneShot(t, f) })
	t.Run("follow_approval_restart", func(t *testing.T) { testFollowApprovalRestart(t, f) })
	t.Run("approval_binding_mismatch", func(t *testing.T) { testApprovalBindingMismatchDoesNotExecute(t, f) })
	t.Run("approval_crash_after_side_effect", func(t *testing.T) { testApprovalCrashAfterSideEffectAtMostOnce(t, f) })
	t.Run("approval_crash_after_side_effect_lost_state_dir", func(t *testing.T) { testApprovalCrashAfterSideEffectDifferentStateDir(t, f) })
	t.Run("approval_legacy_cutover_intact_state_dir", func(t *testing.T) { testApprovalLegacyCutoverIntactStateDir(t, f) })
	t.Run("approval_legacy_cutover_empty_state_dir", func(t *testing.T) { testApprovalLegacyCutoverEmptyStateDir(t, f) })
	t.Run("approval_ordinary_head_change_cas", func(t *testing.T) { testApprovalOrdinaryHeadChangeCAS(t, f) })
	t.Run("session_listing", func(t *testing.T) { testSessionListing(t, f) })
	t.Run("wait_for_work", func(t *testing.T) { testWaitForWork(t, f) })
	t.Run("multi_turn_session", func(t *testing.T) { testMultiTurnSession(t, f) })
	t.Run("multiturn_follow_node", func(t *testing.T) { testFollowModeNode(t, f) })
	t.Run("daemon_queued_task_and_follow_up", func(t *testing.T) { testDaemonQueuedTaskAndFollowUp(t, f) })
	t.Run("daemon_multi_session", func(t *testing.T) { testDaemonMultiSession(t, f) })
	t.Run("daemon_restart_pending_turn", func(t *testing.T) { testDaemonRestartPendingTurn(t, f) })
	t.Run("daemon_approval", func(t *testing.T) { testDaemonApproval(t, f) })
	t.Run("daemon_approval_restart", func(t *testing.T) { testDaemonApprovalRestart(t, f) })
	t.Run("admin_phase_a", func(t *testing.T) { testAdminConsole(t, f) })
	t.Run("admin_a2a_list", func(t *testing.T) { testAdminA2AList(t, f) })
	t.Run("admin_phase_b1", func(t *testing.T) { testAdminPhaseB1(t, f) })
	t.Run("admin_usage_snapshots", func(t *testing.T) { testAdminUsageSnapshots(t, f) })
	t.Run("admin_audit_events", func(t *testing.T) { testAdminAuditEvents(t, f) })
	t.Run("admin_history", func(t *testing.T) { testAdminHistory(t, f) })
	t.Run("builtin_control_tools", func(t *testing.T) { testBuiltinControlTools(t, f) })
	t.Run("node_setup_interactive", func(t *testing.T) { testNodeSetupInteractive(t, f) })
	t.Run("node_setup_enroll_token_idempotent", func(t *testing.T) { testNodeSetupEnrollTokenAndIdempotentReuse(t, f) })
	t.Run("node_setup_remote_config", func(t *testing.T) { testNodeSetupRemoteConfig(t, f) })
	t.Run("node_setup_system_no_run", func(t *testing.T) { testNodeSetupSystemNoRun(t, f) })

	// The Hub must drain on its own signal and exit 0 after every feature path.
	f.shutdown(t)
}

// testNoToolTurn is the original coverage: one no-tool LLM turn completes,
// persists exactly one assistant message, releases the lease, leaves the
// worktree byte-for-byte unchanged, and rejects a second Node start.
func testNoToolTurn(t *testing.T, f *e2eFixture) {
	// The task description itself is the user instruction: it is persisted by
	// StartTaskSession and picked up by the real Node without test-side prompt
	// injection.
	_, sessionID := f.newSession(t, "Real binary E2E task", realE2EPrompt)

	// 1. Drive the real Node to acquire the lease and complete the turn.
	node := f.startNode(t, f.nodeArgs(sessionID, "no-tool"))
	if err := node.wait(2 * time.Minute); err != nil {
		t.Fatalf("agent-node turn failed: %v\n%s", err, f.h.logTail("agent-node-no-tool"))
	}
	if got := f.stub.Count(stubKindText); got != 1 {
		t.Fatalf("model stub saw %d no-tool requests, want 1 (stub error: %s)", got, f.stub.LastError())
	}
	if got := f.stub.Count(stubKindPostToolText); got != 0 {
		t.Fatalf("no-tool turn unexpectedly produced %d post-tool requests", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected the request: %s", err)
	}

	// 2. The final assistant reply, session terminal state, and released lease
	// must all agree.
	final := f.h.readSessionState(sessionID, f.worktree)
	f.h.assertCompleted(t, final, sessionID)
	if final.assistantID == nil || final.headMessageID == nil || *final.assistantID != *final.headMessageID {
		t.Fatalf("session head_message_id = %v, want assistant message %v", uuidPtr(final.headMessageID), uuidPtr(final.assistantID))
	}
	if final.assistantBlocks != 1 || final.textContent != realE2EReply {
		t.Fatalf("unexpected assistant blocks: %+v", final)
	}

	// 3. A second Node start on the same completed session must be rejected
	// without adding a message or block.
	second := f.startNode(t, f.nodeArgs(sessionID, "no-tool-restart"))
	if err := second.wait(90 * time.Second); err == nil {
		t.Fatalf("second agent-node start unexpectedly succeeded\n%s", f.h.logTail("agent-node-no-tool-restart"))
	}
	secondLog := f.h.logTail("agent-node-no-tool-restart")
	if !strings.Contains(secondLog, "session_terminal") {
		t.Fatalf("second agent-node did not fail on the terminal session:\n%s", secondLog)
	}
	if got := f.stub.Count(stubKindText); got != 1 {
		t.Fatalf("restart reached the model again: %d text requests, want 1", got)
	}
	afterRestart := f.h.readSessionState(sessionID, f.worktree)
	if afterRestart.messageCount != final.messageCount ||
		afterRestart.assistantCount != final.assistantCount ||
		afterRestart.blockCount != final.blockCount ||
		afterRestart.textContent != final.textContent {
		t.Fatalf("node restart wrote duplicate data: before=%+v after=%+v", final, afterRestart)
	}
	if afterRestart.status != "completed" || afterRestart.leaseSessionID != nil {
		t.Fatalf("restart changed terminal state: status=%s lease_session=%v", afterRestart.status, afterRestart.leaseSessionID)
	}

	// 4. The worktree is byte-for-byte unchanged: no tool ran, so no edits.
	assertRepoUnchanged(t, f.repoDir, f.baseSHA)

	// 5. The HubControl ListMessages RPC agrees with the persisted branch and
	// the first user message is the task instruction, persisted once.
	messages := listMessages(t, f.clients.hub, sessionID)
	if len(messages) != 2 {
		t.Fatalf("ListMessages returned %d messages, want instruction+assistant", len(messages))
	}
	if messages[0].GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER || messageText(messages[0]) != realE2EPrompt {
		t.Fatalf("instruction message = %s %q, want user %q",
			messages[0].GetRole(), messageText(messages[0]), realE2EPrompt)
	}
	last := messages[len(messages)-1]
	if last.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT {
		t.Fatalf("last message role = %s, want assistant", last.GetRole())
	}
}

// testSingleSessionHandoff proves the formal single-session handoff contract:
// the CLI-registered worktree is discoverable through ListWorktrees, the
// StartTaskSession response carries the resolved session worktree/device, and
// a real Node launched with those values (forcing single-session mode) leases
// the worktree and completes one turn.
func testSingleSessionHandoff(t *testing.T, f *e2eFixture) {
	taskID := f.newTask(t, "Single-session handoff task", realE2EPrompt)
	resp, err := f.clients.board.StartTaskSession(context.Background(), connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		TaskId:         taskID,
		AgentId:        f.agentID,
		IdempotencyKey: "real-e2e-handoff-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession(handoff): %v", err)
	}
	if resp.Msg.GetQueued() {
		t.Fatalf("handoff start unexpectedly queued: %s", resp.Msg.GetQueueReason())
	}
	sessionID := resp.Msg.GetSessionId()
	if resp.Msg.GetWorktreeId() != f.worktree || resp.Msg.GetDeviceId() != f.device.DeviceID {
		t.Fatalf("start response worktree/device = %q/%q, want %s/%s",
			resp.Msg.GetWorktreeId(), resp.Msg.GetDeviceId(), f.worktree, f.device.DeviceID)
	}

	// The desktop resolves the registered local_path from ListWorktrees.
	listResp, err := f.clients.hub.ListWorktrees(context.Background(), connect.NewRequest(&hubv1.ListWorktreesRequest{
		DeviceId: f.device.DeviceID,
	}))
	if err != nil {
		t.Fatalf("ListWorktrees(handoff): %v", err)
	}
	localPath := ""
	for _, wt := range listResp.Msg.GetWorktrees() {
		if wt.GetId() == resp.Msg.GetWorktreeId() {
			localPath = wt.GetLocalPath()
		}
	}
	if localPath != f.repoDir {
		t.Fatalf("ListWorktrees local_path = %q, want %q", localPath, f.repoDir)
	}

	before := f.stub.Count(stubKindText)
	node := f.startNode(t, nodeRunArgs{
		name:       "agent-node-handoff",
		hubURL:     f.hubURL,
		workspace:  f.boot.WorkspaceID,
		sessionID:  sessionID,
		worktreeID: resp.Msg.GetWorktreeId(),
		repoDir:    localPath,
		modelID:    f.modelID,
		token:      f.device.SessionToken,
		stateDir:   filepath.Join(f.h.tempDir, "node-state-handoff"),
		socket:     filepath.Join(f.h.tempDir, "node-handoff.sock"),
		handoff:    true,
	})
	if err := node.wait(2 * time.Minute); err != nil {
		t.Fatalf("handoff agent-node failed: %v\n%s", err, f.h.logTail("agent-node-handoff"))
	}
	if got := f.stub.Count(stubKindText); got != before+1 {
		t.Fatalf("model stub text requests = %d, want %d", got, before+1)
	}
	final := f.h.readSessionState(sessionID, f.repoDir)
	f.h.assertCompleted(t, final, sessionID)
	if final.assistantCount != 1 || final.textContent != realE2EReply {
		t.Fatalf("handoff turn state = %+v", final)
	}
	assertRepoUnchanged(t, f.repoDir, f.baseSHA)
}
