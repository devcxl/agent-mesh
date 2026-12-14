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

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// testApprovalFlow drives the full human-in-the-loop path: the local model stub
// asks for a write_file call, the built Node freezes a safety checkpoint, creates
// a real approval batch, releases its lease, and waits; the test resolves the
// approval through the real ApprovalService; the Node re-acquires the lease,
// executes the write, completes a second model round, and persists the final
// assistant message.
func testApprovalFlow(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	// The description is persisted as the first user instruction; no separate
	// prompt push is needed.
	taskID, sessionID := f.newSession(t, "Approval fixture task", realE2EApprovalPrompt)

	node := f.startNode(t, f.nodeArgs(sessionID, "approval"))

	// 1. The Node must create a durable pending approval for the write tool.
	var approval *hubv1.ToolApproval
	wsID := f.boot.WorkspaceID
	session := sessionID
	waitFor(t, 90*time.Second, 250*time.Millisecond, "pending write_file approval", func() (bool, error) {
		resp, err := f.clients.approvals.ListPendingApprovals(ctx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
			WorkspaceId: &wsID,
			SessionId:   &session,
			PageSize:    10,
		}))
		if err != nil {
			return false, err
		}
		for _, item := range resp.Msg.GetApprovals() {
			if item.GetSessionId() == sessionID {
				approval = item
				return true, nil
			}
		}
		return false, nil
	})
	if approval.GetToolName() != "write_file" {
		t.Fatalf("pending approval tool = %q, want write_file", approval.GetToolName())
	}
	if approval.GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING {
		t.Fatalf("approval status = %s, want PENDING", approval.GetStatus())
	}
	if approval.GetMessageBlockId() == "" || approval.GetCheckpointId() == "" {
		t.Fatalf("approval missing block/checkpoint: %+v", approval)
	}
	if !strings.Contains(approval.GetArgumentsSnapshotJson(), realE2EApprovalPath) {
		t.Fatalf("approval arguments do not mention %s: %s", realE2EApprovalPath, approval.GetArgumentsSnapshotJson())
	}

	// 2. GetApproval exposes the batch shape and the task binding the UI uses.
	detail, err := f.clients.approvals.GetApproval(ctx, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &wsID,
	}))
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if detail.Msg.GetBatchPendingCount() != 1 || detail.Msg.GetBatchTotalCount() != 1 {
		t.Fatalf("approval batch counts = %d/%d, want 1/1", detail.Msg.GetBatchPendingCount(), detail.Msg.GetBatchTotalCount())
	}
	if detail.Msg.GetApproval().GetTaskId() != taskID {
		t.Fatalf("approval task = %q, want %q", detail.Msg.GetApproval().GetTaskId(), taskID)
	}

	// 3. Resolve through the real ApprovalService. The Node polls GetApproval, so
	// no in-process wakeup shortcut is used here.
	resolved, err := f.clients.approvals.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		ApprovalId:     approval.GetId(),
		Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		DecisionNote:   "approved by real e2e",
		IdempotencyKey: "real-e2e-approve",
	}))
	if err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	if !resolved.Msg.GetWonCas() {
		t.Fatal("ResolveApproval did not win the compare-and-swap")
	}
	if resolved.Msg.GetRemainingPendingInBatch() != 0 {
		t.Fatalf("remaining pending = %d, want 0", resolved.Msg.GetRemainingPendingInBatch())
	}
	if resolved.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved approval status = %s, want APPROVED", resolved.Msg.GetApproval().GetStatus())
	}

	// 4. The Node must resume, execute the approved write, make the second model
	// call, persist the final assistant text, and exit 0.
	if err := node.wait(2 * time.Minute); err != nil {
		t.Fatalf("agent-node approval turn failed: %v\n%s", err, f.h.logTail("agent-node-approval"))
	}
	if got := f.stub.Count(stubKindToolCall); got != 1 {
		t.Fatalf("approval tool-call requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText); got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1 (node did not resume)", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected a request: %s", err)
	}

	// 5. The real Node wrote the approved file inside the worktree.
	data, err := os.ReadFile(filepath.Join(f.repoDir, realE2EApprovalPath))
	if err != nil {
		t.Fatalf("read approved write: %v", err)
	}
	if string(data) != realE2EApprovalContent {
		t.Fatalf("approved file content = %q, want %q", data, realE2EApprovalContent)
	}

	// 6. The persisted branch contains tool_use, tool_result, and the final
	// assistant text, all readable through the real HubControl RPC.
	messages := listMessages(t, f.clients.hub, sessionID)
	var (
		sawToolUse    bool
		sawToolResult bool
		finalText     string
	)
	for _, msg := range messages {
		for _, block := range msg.GetBlocks() {
			switch block.GetBlockType() {
			case hubv1.BlockType_BLOCK_TYPE_TOOL_USE:
				if strings.Contains(block.GetPayloadJson(), "write_file") {
					sawToolUse = true
				}
			case hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				if strings.Contains(block.GetContent(), "wrote") || strings.Contains(block.GetPayloadJson(), "wrote") {
					sawToolResult = true
				}
			case hubv1.BlockType_BLOCK_TYPE_TEXT:
				if msg.GetRole() == hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT && block.GetContent() == realE2EReply {
					finalText = block.GetContent()
				}
			}
		}
	}
	if !sawToolUse || !sawToolResult {
		t.Fatalf("persisted branch missing tool_use/tool_result (use=%v result=%v)", sawToolUse, sawToolResult)
	}
	if finalText != realE2EReply {
		t.Fatalf("final assistant text = %q, want %q", finalText, realE2EReply)
	}

	// 7. The approval is no longer pending and its decision is durably APPROVED.
	finalApproval, err := f.clients.approvals.GetApproval(ctx, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &wsID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after resolve: %v", err)
	}
	if finalApproval.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("final approval status = %s, want APPROVED", finalApproval.Msg.GetApproval().GetStatus())
	}
	if finalApproval.Msg.GetApproval().GetDecidedAt() == nil || finalApproval.Msg.GetApproval().GetDecidedByUserId() == "" {
		t.Fatalf("approval decision metadata missing: %+v", finalApproval.Msg.GetApproval())
	}
	pending, err := f.clients.approvals.ListPendingApprovals(ctx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
		WorkspaceId: &wsID,
		SessionId:   &session,
		PageSize:    10,
	}))
	if err != nil {
		t.Fatalf("ListPendingApprovals after resolve: %v", err)
	}
	if len(pending.Msg.GetApprovals()) != 0 {
		t.Fatalf("pending approvals after resolve = %d, want 0", len(pending.Msg.GetApprovals()))
	}
}

func prepareApprovalRestartCounter(t *testing.T, f *e2eFixture) string {
	t.Helper()
	path := filepath.Join(f.repoDir, realE2EApprovalRestartPath)
	if err := os.WriteFile(path, []byte(realE2EApprovalRestartBefore), 0o644); err != nil {
		t.Fatalf("write approval restart counter: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	return path
}

func waitPendingApproval(t *testing.T, f *e2eFixture, sessionID string) *hubv1.ToolApproval {
	t.Helper()
	ctx := context.Background()
	wsID := f.boot.WorkspaceID
	session := sessionID
	var approval *hubv1.ToolApproval
	waitFor(t, 90*time.Second, 250*time.Millisecond, "pending edit_file approval for "+sessionID, func() (bool, error) {
		resp, err := f.clients.approvals.ListPendingApprovals(ctx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
			WorkspaceId: &wsID,
			SessionId:   &session,
			PageSize:    10,
		}))
		if err != nil {
			return false, err
		}
		for _, item := range resp.Msg.GetApprovals() {
			if item.GetSessionId() == sessionID {
				approval = item
				return true, nil
			}
		}
		return false, nil
	})
	if approval.GetToolName() != "edit_file" {
		t.Fatalf("pending approval tool = %q, want edit_file", approval.GetToolName())
	}
	if approval.GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING {
		t.Fatalf("approval status = %s, want PENDING", approval.GetStatus())
	}
	if approval.GetMessageBlockId() == "" || approval.GetCheckpointId() == "" || approval.GetExpectedGitTreeSha() == "" {
		t.Fatalf("approval missing block/checkpoint/tree: %+v", approval)
	}
	if !strings.Contains(approval.GetArgumentsSnapshotJson(), realE2EApprovalRestartPath) {
		t.Fatalf("approval arguments do not mention %s: %s", realE2EApprovalRestartPath, approval.GetArgumentsSnapshotJson())
	}
	return approval
}

func pendingApprovalIDs(t *testing.T, f *e2eFixture, sessionID string) []string {
	t.Helper()
	wsID := f.boot.WorkspaceID
	session := sessionID
	resp, err := f.clients.approvals.ListPendingApprovals(context.Background(), connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
		WorkspaceId: &wsID,
		SessionId:   &session,
		PageSize:    10,
	}))
	if err != nil {
		t.Fatalf("ListPendingApprovals(%s): %v", sessionID, err)
	}
	ids := make([]string, 0, len(resp.Msg.GetApprovals()))
	for _, item := range resp.Msg.GetApprovals() {
		ids = append(ids, item.GetId())
	}
	return ids
}

func resolveApprovalAfterRestart(t *testing.T, f *e2eFixture, approvalID string, decision hubv1.ApprovalDecision, note string) *hubv1.ResolveApprovalResponse {
	t.Helper()
	resp, err := f.clients.approvals.ResolveApproval(context.Background(), connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		ApprovalId:     approvalID,
		Decision:       decision,
		DecisionNote:   note,
		IdempotencyKey: "real-e2e-restart-resolve-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	if !resp.Msg.GetWonCas() {
		t.Fatal("ResolveApproval after restart did not win the compare-and-swap")
	}
	if resp.Msg.GetRemainingPendingInBatch() != 0 {
		t.Fatalf("remaining pending after resolve = %d, want 0", resp.Msg.GetRemainingPendingInBatch())
	}
	return resp.Msg
}

func killNodeProcess(t *testing.T, f *e2eFixture, proc *managedProcess) {
	t.Helper()
	if proc.exited() {
		t.Fatalf("%s exited before it could be killed\n%s", proc.name, f.h.logTail(proc.name))
	}
	if err := proc.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill %s: %v", proc.name, err)
	}
	_ = proc.wait(10 * time.Second)
}

func waitForNodeLog(t *testing.T, f *e2eFixture, proc *managedProcess, substr string, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, 100*time.Millisecond, proc.name+" log "+substr, func() (bool, error) {
		return strings.Contains(f.h.logTail(proc.name), substr), nil
	})
}

func readCounter(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read counter %s: %v", path, err)
	}
	return string(data)
}

func assertApprovalRestartMessages(t *testing.T, f *e2eFixture, sessionID, wantToolResult string) {
	t.Helper()
	messages := listMessages(t, f.clients.hub, sessionID)
	assertRoles(t, messages, []hubv1.MessageRole{
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		hubv1.MessageRole_MESSAGE_ROLE_TOOL,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	})
	toolUses, toolResults := 0, 0
	var finalText string
	for _, msg := range messages {
		for _, block := range msg.GetBlocks() {
			switch block.GetBlockType() {
			case hubv1.BlockType_BLOCK_TYPE_TOOL_USE:
				if strings.Contains(block.GetPayloadJson(), "edit_file") {
					toolUses++
				}
			case hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				toolResults++
				if !strings.Contains(block.GetContent(), wantToolResult) &&
					!strings.Contains(block.GetPayloadJson(), wantToolResult) {
					t.Fatalf("tool_result content = %q/%q, want %q",
						block.GetContent(), block.GetPayloadJson(), wantToolResult)
				}
			case hubv1.BlockType_BLOCK_TYPE_TEXT:
				if msg.GetRole() == hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT && block.GetContent() == realE2EReply {
					finalText = block.GetContent()
				}
			}
		}
	}
	if toolUses != 1 || toolResults != 1 {
		t.Fatalf("persisted tool_use/tool_result = %d/%d, want 1/1: %s", toolUses, toolResults, messageSummary(messages))
	}
	if finalText != realE2EReply {
		t.Fatalf("final assistant text = %q, want %q", finalText, realE2EReply)
	}
}

// testApprovalRestartOneShot proves a one-shot node killed while waiting for
// approval leaves the approval durable and decidable; a decision that lands
// before the restarted process starts is resumed exactly once (edit_file's
// A -> AB -> ABB mutation is the side-effect counter).
func testApprovalRestartOneShot(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval restart one-shot", realE2EApprovalRestartPrompt)

	first := f.startNode(t, f.nodeArgs(sessionID, "approval-restart-first"))
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "lease released during approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	killNodeProcess(t, f, first)

	// The approval remains durable and visible to the user after the crash.
	ids := pendingApprovalIDs(t, f, sessionID)
	if len(ids) != 1 || ids[0] != approval.GetId() {
		t.Fatalf("pending approvals after kill = %v, want [%s]", ids, approval.GetId())
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("tool side effect happened before decision: %q", got)
	}

	// Decide while no node process is running.
	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved after one-shot restart")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}

	second := f.startNode(t, f.nodeArgs(sessionID, "approval-restart-second"))
	if err := second.wait(2 * time.Minute); err != nil {
		t.Fatalf("restarted one-shot node failed: %v\n%s", err, f.h.logTail(second.name))
	}

	if got := readCounter(t, counterPath); got != realE2EApprovalRestartAfter {
		t.Fatalf("side-effect counter = %q, want exactly one edit %q", got, realE2EApprovalRestartAfter)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected a request: %s", err)
	}
	assertApprovalRestartMessages(t, f, sessionID, "edited")
	final := f.h.readSessionState(sessionID, f.worktree)
	if final.status != "completed" || final.leaseSessionID != nil || final.leaseExpiresAt != nil {
		t.Fatalf("final one-shot state = status:%s lease=%v/%v, want completed/unleased",
			final.status, uuidPtr(final.leaseSessionID), final.leaseExpiresAt)
	}
	detail, err := f.clients.approvals.GetApproval(context.Background(), connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after restart resume: %v", err)
	}
	if detail.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("final approval status = %s, want APPROVED", detail.Msg.GetApproval().GetStatus())
	}
	if pending := pendingApprovalIDs(t, f, sessionID); len(pending) != 0 {
		t.Fatalf("pending approvals after resume = %v, want none", pending)
	}
}

// testFollowApprovalRestart proves a follow-mode node killed during
// waiting_approval can be restarted, still present the pending approval, and
// reject it without executing the tool, then park the session in waiting_input.
func testFollowApprovalRestart(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval restart follow", realE2EApprovalRestartPrompt)

	firstArgs := f.nodeArgs(sessionID, "approval-restart-follow-first")
	firstArgs.follow = true
	firstArgs.maxTurns = 1
	first := f.startNode(t, firstArgs)
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "follow lease released during approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	killNodeProcess(t, f, first)

	secondArgs := f.nodeArgs(sessionID, "approval-restart-follow-second")
	secondArgs.follow = true
	secondArgs.maxTurns = 1
	second := f.startNode(t, secondArgs)
	waitForNodeLog(t, f, second, "reattaching to durable approval pause", 30*time.Second)
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("restarted follow node executed before decision: %q", got)
	}
	if ids := pendingApprovalIDs(t, f, sessionID); len(ids) != 1 || ids[0] != approval.GetId() {
		t.Fatalf("pending approvals before reject = %v, want [%s]", ids, approval.GetId())
	}

	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED, "rejected after follow restart")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED {
		t.Fatalf("resolved status = %s, want REJECTED", resolved.GetApproval().GetStatus())
	}
	if err := second.wait(2 * time.Minute); err != nil {
		t.Fatalf("restarted follow node failed: %v\n%s", err, f.h.logTail(second.name))
	}

	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("rejected tool modified counter: %q", got)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1", got)
	}
	assertApprovalRestartMessages(t, f, sessionID, "rejected by user")
	state := f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	detail, err := f.clients.approvals.GetApproval(context.Background(), connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after reject resume: %v", err)
	}
	if detail.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED {
		t.Fatalf("final approval status = %s, want REJECTED", detail.Msg.GetApproval().GetStatus())
	}
}

// testDaemonApprovalRestart proves a resident daemon killed during
// waiting_approval is replaced by a fresh daemon that discovers the approval
// resume lane, reattaches to the still-pending approval, and executes the
// approved edit exactly once after the user decides.
func testDaemonApprovalRestart(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.queueTaskSession(t, f.worktree, "Daemon approval restart task", realE2EApprovalRestartPrompt)

	first := f.startNode(t, f.daemonArgs("approval-restart", 1))
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "daemon lease released during approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	killNodeProcess(t, f, first)

	if ids := pendingApprovalIDs(t, f, sessionID); len(ids) != 1 || ids[0] != approval.GetId() {
		t.Fatalf("pending approvals after daemon kill = %v, want [%s]", ids, approval.GetId())
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("daemon executed tool before decision: %q", got)
	}

	secondArgs := f.daemonArgs("approval-restart-fresh", 1)
	second := f.startNode(t, secondArgs)
	waitForNodeLog(t, f, second, "daemon picked up approval resume", 60*time.Second)
	if ids := pendingApprovalIDs(t, f, sessionID); len(ids) != 1 || ids[0] != approval.GetId() {
		t.Fatalf("pending approvals after daemon reattach = %v, want [%s]", ids, approval.GetId())
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("reattached daemon executed tool before decision: %q", got)
	}

	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved after daemon restart")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}
	waitForAssistantCount(t, f, sessionID, 2)
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartAfter {
		t.Fatalf("side-effect counter = %q, want exactly one edit %q", got, realE2EApprovalRestartAfter)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected a request: %s", err)
	}
	assertApprovalRestartMessages(t, f, sessionID, "edited")
	state := f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	detail, err := f.clients.approvals.GetApproval(context.Background(), connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after daemon restart resume: %v", err)
	}
	if detail.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("final approval status = %s, want APPROVED", detail.Msg.GetApproval().GetStatus())
	}
	if pending := pendingApprovalIDs(t, f, sessionID); len(pending) != 0 {
		t.Fatalf("pending approvals after daemon resume = %v, want none", pending)
	}
	if err := second.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("restarted daemon did not exit cleanly: %v\n%s", err, f.h.logTail(second.name))
	}
}

// testApprovalBindingMismatchDoesNotExecute tampers with the durable approval
// row so its approved arguments conflict with the persisted tool_use block.
// Recovery must reject the binding mismatch and persist a deterministic
// tool_result without executing the side effect.
func testApprovalBindingMismatchDoesNotExecute(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval binding mismatch", realE2EApprovalRestartPrompt)

	first := f.startNode(t, f.nodeArgs(sessionID, "approval-binding-first"))
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "lease released during approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	killNodeProcess(t, f, first)

	conflictingArgs := `{"path":"` + realE2EApprovalRestartPath + `","old_string":"A","new_string":"CONFLICT"}`
	if _, err := f.h.adminPool.Exec(context.Background(),
		`UPDATE tool_approvals SET arguments_snapshot = $2::jsonb WHERE id = $1`,
		approval.GetId(), conflictingArgs); err != nil {
		t.Fatalf("tamper approval arguments: %v", err)
	}
	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved after binding tamper")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}

	second := f.startNode(t, f.nodeArgs(sessionID, "approval-binding-second"))
	if err := second.wait(2 * time.Minute); err != nil {
		t.Fatalf("binding-mismatch restarted node failed: %v\n%s", err, f.h.logTail(second.name))
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("conflicting approval executed side effect: counter=%q, want %q", got, realE2EApprovalRestartBefore)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1", got)
	}
	assertApprovalRestartMessages(t, f, sessionID, "approval binding rejected")
	final := f.h.readSessionState(sessionID, f.worktree)
	assertCompletedState(t, final)
}

func assertCompletedState(t *testing.T, state sessionState) {
	t.Helper()
	if state.status != "completed" || state.leaseSessionID != nil || state.leaseExpiresAt != nil {
		t.Fatalf("final one-shot state = status:%s lease=%v/%v, want completed/unleased",
			state.status, uuidPtr(state.leaseSessionID), state.leaseExpiresAt)
	}
}

// testApprovalCrashAfterSideEffectAtMostOnce kills the node after the approved
// edit_file side effect has happened but while the runtime is still blocked
// before it can persist a journal completion or tool_result. The independent
// marker file outside the worktree proves the tool executed once; the restarted
// node must fail closed (ambiguous in-flight claim) instead of replaying the
// edit a second time.
func testApprovalCrashAfterSideEffectAtMostOnce(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	markerPath := filepath.Join(f.h.tempDir, "approval-crash-marker-"+uuid.NewString()+".txt")
	sharedStateDir := filepath.Join(f.h.tempDir, "node-state-approval-crash-shared")
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval crash after side effect", realE2EApprovalRestartPrompt)

	firstArgs := f.nodeArgs(sessionID, "approval-crash-first")
	firstArgs.stateDir = sharedStateDir
	firstArgs.leaseSeconds = 3
	firstArgs.afterToolEffectMarker = markerPath
	firstArgs.pauseAfterToolEffect = true
	first := f.startNode(t, firstArgs)
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "lease released during approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved before crash window")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}

	// Wait for the tool side effect and the independent marker written after it,
	// then kill while the runtime is still paused before journal completion.
	waitFor(t, 30*time.Second, 100*time.Millisecond, "independent post-side-effect marker", func() (bool, error) {
		data, err := os.ReadFile(markerPath)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		return strings.TrimSpace(string(data)) != "", nil
	})
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartAfter {
		t.Fatalf("side effect before kill = %q, want %q", got, realE2EApprovalRestartAfter)
	}
	killNodeProcess(t, f, first)

	// The first process held the lease when it died; wait for its 3s TTL so the
	// restarted node can take over the same fenced epoch.
	waitFor(t, 20*time.Second, 200*time.Millisecond, "crashed node lease expiry", func() (bool, error) {
		var expires *time.Time
		if err := f.h.adminPool.QueryRow(context.Background(),
			`SELECT lease_expires_at FROM worktrees WHERE id = $1`, f.worktree).Scan(&expires); err != nil {
			return false, err
		}
		return expires == nil || !expires.After(time.Now()), nil
	})
	// No tool result was persisted before the crash; the next process must
	// reconcile the in-flight journal claim as ambiguous and not execute again.
	preRestart := listMessages(t, f.clients.hub, sessionID)
	for _, msg := range preRestart {
		for _, block := range msg.GetBlocks() {
			if block.GetBlockType() == hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT {
				t.Fatalf("tool_result persisted before crash window: %+v", block)
			}
		}
	}

	secondArgs := f.nodeArgs(sessionID, "approval-crash-second")
	secondArgs.stateDir = sharedStateDir
	second := f.startNode(t, secondArgs)
	if err := second.wait(2 * time.Minute); err != nil {
		t.Fatalf("crash-window restarted node failed: %v\n%s", err, f.h.logTail(second.name))
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartAfter {
		t.Fatalf("side-effect counter after restart = %q, want exactly once %q", got, realE2EApprovalRestartAfter)
	}
	markerData, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read independent marker: %v", err)
	}
	markerLines := strings.Split(strings.TrimSpace(string(markerData)), "\n")
	if len(markerLines) != 1 || strings.TrimSpace(markerLines[0]) == "" {
		t.Fatalf("independent execution marker = %q, want exactly one execution", markerData)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected a request: %s", err)
	}
	assertApprovalRestartMessages(t, f, sessionID, "refusing to replay")
	assertCompletedState(t, f.h.readSessionState(sessionID, f.worktree))
	detail, err := f.clients.approvals.GetApproval(context.Background(), connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after crash resume: %v", err)
	}
	if detail.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("final approval status = %s, want APPROVED", detail.Msg.GetApproval().GetStatus())
	}
}

// testApprovalCrashAfterSideEffectDifferentStateDir is the lost-state replay
// proof for the Hub-authoritative execution claim: the first node dies after the
// external side effect but before completion, and the restarted node uses a
// completely different/empty state directory (no local journal). The Hub claim
// remains in-flight and must fail closed without re-executing the side effect.
func testApprovalCrashAfterSideEffectDifferentStateDir(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	markerPath := filepath.Join(f.h.tempDir, "approval-crash-different-state-marker-"+uuid.NewString()+".txt")
	firstStateDir := filepath.Join(f.h.tempDir, "node-state-approval-crash-a-"+uuid.NewString())
	secondStateDir := filepath.Join(f.h.tempDir, "node-state-approval-crash-b-"+uuid.NewString())
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval crash different state dir", realE2EApprovalRestartPrompt)

	firstArgs := f.nodeArgs(sessionID, "approval-crash-lost-first")
	firstArgs.stateDir = firstStateDir
	firstArgs.leaseSeconds = 3
	firstArgs.afterToolEffectMarker = markerPath
	firstArgs.pauseAfterToolEffect = true
	first := f.startNode(t, firstArgs)
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "lease released during approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved before lost-state crash window")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}
	waitFor(t, 30*time.Second, 100*time.Millisecond, "independent post-side-effect marker", func() (bool, error) {
		data, err := os.ReadFile(markerPath)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		return strings.TrimSpace(string(data)) != "", nil
	})
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartAfter {
		t.Fatalf("side effect before kill = %q, want %q", got, realE2EApprovalRestartAfter)
	}
	killNodeProcess(t, f, first)
	waitFor(t, 20*time.Second, 200*time.Millisecond, "crashed node lease expiry", func() (bool, error) {
		var expires *time.Time
		if err := f.h.adminPool.QueryRow(context.Background(),
			`SELECT lease_expires_at FROM worktrees WHERE id = $1`, f.worktree).Scan(&expires); err != nil {
			return false, err
		}
		return expires == nil || !expires.After(time.Now()), nil
	})

	secondArgs := f.nodeArgs(sessionID, "approval-crash-lost-second")
	secondArgs.stateDir = secondStateDir
	second := f.startNode(t, secondArgs)
	if err := second.wait(2 * time.Minute); err != nil {
		t.Fatalf("lost-state restarted node failed: %v\n%s", err, f.h.logTail(second.name))
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartAfter {
		t.Fatalf("side-effect counter after lost-state restart = %q, want exactly once %q", got, realE2EApprovalRestartAfter)
	}
	markerData, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read independent marker: %v", err)
	}
	markerLines := strings.Split(strings.TrimSpace(string(markerData)), "\n")
	if len(markerLines) != 1 || strings.TrimSpace(markerLines[0]) == "" {
		t.Fatalf("independent execution marker = %q, want exactly one execution", markerData)
	}
	if _, err := os.Stat(filepath.Join(secondStateDir, "approval-journal")); !os.IsNotExist(err) {
		t.Fatalf("restarted node unexpectedly used a local approval journal (err=%v)", err)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected a request: %s", err)
	}
	assertApprovalRestartMessages(t, f, sessionID, "refusing to replay")
	assertCompletedState(t, f.h.readSessionState(sessionID, f.worktree))
}
