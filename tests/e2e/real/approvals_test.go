package real_e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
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

// testApprovalModifiedExecution drives the real modified-approval path: the
// node creates a claim-protocol v1 batch bound to the original arguments, the
// human resolves MODIFIED_APPROVED with different path/content, the Hub must
// rebind the authorized claim fingerprint in the resolve transaction, and the
// node must claim/execute the modified arguments exactly once (writing only the
// modified target, never the original one) and complete the claim.
func testApprovalModifiedExecution(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	beforeToolCalls := f.stub.Count(stubKindModifiedApprovalToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval modified fixture task", realE2EModifiedApprovalPrompt)

	node := f.startNode(t, f.nodeArgs(sessionID, "approval-modified"))

	var approval *hubv1.ToolApproval
	wsID := f.boot.WorkspaceID
	session := sessionID
	waitFor(t, 90*time.Second, 250*time.Millisecond, "pending modified write_file approval", func() (bool, error) {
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
	if !strings.Contains(approval.GetArgumentsSnapshotJson(), realE2EModifiedApprovalOriginalPath) {
		t.Fatalf("original approval snapshot missing original path: %s", approval.GetArgumentsSnapshotJson())
	}

	modifiedRaw, err := json.Marshal(map[string]string{
		"path":    realE2EModifiedApprovalPath,
		"content": realE2EModifiedApprovalContent,
	})
	if err != nil {
		t.Fatal(err)
	}
	modifiedArgs := string(modifiedRaw)
	resolved, err := f.clients.approvals.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:           f.boot.WorkspaceID,
		ApprovalId:            approval.GetId(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: modifiedArgs,
		DecisionNote:          "modified by real e2e",
		IdempotencyKey:        "real-e2e-modified-approve-" + approval.GetId(),
	}))
	if err != nil {
		t.Fatalf("ResolveApproval modified: %v", err)
	}
	if !resolved.Msg.GetWonCas() {
		t.Fatal("ResolveApproval modified did not win the compare-and-swap")
	}
	if resolved.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED {
		t.Fatalf("resolved approval status = %s, want MODIFIED_APPROVED", resolved.Msg.GetApproval().GetStatus())
	}

	if err := node.wait(2 * time.Minute); err != nil {
		t.Fatalf("agent-node modified approval turn failed: %v\n%s", err, f.h.logTail("agent-node-approval-modified"))
	}
	if got := f.stub.Count(stubKindModifiedApprovalToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("modified approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("modified post-tool model requests = %d, want 1", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected a request: %s", err)
	}

	if _, err := os.Stat(filepath.Join(f.repoDir, realE2EModifiedApprovalOriginalPath)); !os.IsNotExist(err) {
		t.Fatalf("original-argument path was written despite MODIFIED_APPROVED (err=%v)", err)
	}
	data, err := os.ReadFile(filepath.Join(f.repoDir, realE2EModifiedApprovalPath))
	if err != nil {
		t.Fatalf("read modified-argument write: %v", err)
	}
	if string(data) != realE2EModifiedApprovalContent {
		t.Fatalf("modified file content = %q, want %q", data, realE2EModifiedApprovalContent)
	}

	// The Hub claim must be completed under the modified-arguments fingerprint.
	wantFP, err := protocol.RedactedJSONFingerprint([]byte(modifiedArgs))
	if err != nil {
		t.Fatal(err)
	}
	var claimStatus, claimFP string
	if err := f.h.adminPool.QueryRow(ctx,
		`SELECT status, arguments_fingerprint FROM approval_execution_claims WHERE approval_id=$1`,
		approval.GetId(),
	).Scan(&claimStatus, &claimFP); err != nil {
		t.Fatalf("query modified execution claim: %v", err)
	}
	if claimStatus != "completed" {
		t.Fatalf("modified execution claim status = %q, want completed", claimStatus)
	}
	if claimFP != wantFP {
		t.Fatalf("modified execution claim fingerprint = %s, want %s", claimFP, wantFP)
	}

	finalApproval, err := f.clients.approvals.GetApproval(ctx, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &wsID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after modified resume: %v", err)
	}
	if finalApproval.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED {
		t.Fatalf("final approval status = %s, want MODIFIED_APPROVED", finalApproval.Msg.GetApproval().GetStatus())
	}
	if !strings.Contains(finalApproval.Msg.GetApproval().GetModifiedArgumentsJson(), realE2EModifiedApprovalPath) {
		t.Fatalf("final modified arguments = %s", finalApproval.Msg.GetApproval().GetModifiedArgumentsJson())
	}

	messages := listMessages(t, f.clients.hub, sessionID)
	var sawToolUse, sawToolResult bool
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
			}
		}
	}
	if !sawToolUse || !sawToolResult {
		t.Fatalf("modified branch missing tool_use/tool_result (use=%v result=%v)", sawToolUse, sawToolResult)
	}
	assertCompletedState(t, f.h.readSessionState(sessionID, f.worktree))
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

// testApprovalLegacyCutoverIntactStateDir proves a pre-cutover/legacy approval
// (no Hub execution claim row) with a dangling approved tool_use head cannot
// be auto-executed by an upgraded node even when the old node state directory
// (including a legacy local journal file) is intact. The new node publishes a
// deterministic non-executing fail-closed tool_result and never executes the
// side effect.
func testApprovalLegacyCutoverIntactStateDir(t *testing.T, f *e2eFixture) {
	testApprovalLegacyCutover(t, f, true)
}

// testApprovalLegacyCutoverEmptyStateDir is the same legacy cutover proof with
// an empty/new node state directory, showing intact vs missing state dirs are
// indistinguishable and both fail closed without execution.
func testApprovalLegacyCutoverEmptyStateDir(t *testing.T, f *e2eFixture) {
	testApprovalLegacyCutover(t, f, false)
}

func testApprovalLegacyCutover(t *testing.T, f *e2eFixture, intactStateDir bool) {
	counterPath := prepareApprovalRestartCounter(t, f)
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval legacy cutover", realE2EApprovalRestartPrompt)
	sharedDir := filepath.Join(f.h.tempDir, "node-state-legacy-cutover-"+uuid.NewString())

	firstArgs := f.nodeArgs(sessionID, "legacy-cutover-first-"+uuid.NewString())
	firstArgs.stateDir = sharedDir
	first := f.startNode(t, firstArgs)
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "lease released during legacy approval pause", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})
	killNodeProcess(t, f, first)

	// Simulate a pre-cutover/old-node approval: delete the claim-protocol row
	// so no durable Hub claim proves execution authority. Legacy approvals are
	// never backfilled.
	if _, err := f.h.adminPool.Exec(context.Background(),
		`DELETE FROM approval_execution_claims WHERE approval_id = $1`, approval.GetId()); err != nil {
		t.Fatalf("delete claim row to simulate legacy approval: %v", err)
	}
	var claimsAfterDelete int
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*) FROM approval_execution_claims WHERE approval_id = $1`, approval.GetId()).Scan(&claimsAfterDelete); err != nil {
		t.Fatal(err)
	}
	if claimsAfterDelete != 0 {
		t.Fatalf("legacy approval still has %d claim rows", claimsAfterDelete)
	}

	secondStateDir := filepath.Join(f.h.tempDir, "node-state-legacy-cutover-empty-"+uuid.NewString())
	if intactStateDir {
		// Seed a legacy local-journal file from the old node. Production code
		// must ignore it in favour of the Hub claim protocol and fail closed.
		legacyDir := filepath.Join(sharedDir, "approval-journal", sessionID)
		if err := os.MkdirAll(legacyDir, 0o700); err != nil {
			t.Fatalf("mkdir legacy journal: %v", err)
		}
		legacyJournal := `{"approval_id":"` + approval.GetId() + `","tool_call_id":"legacy-call","block_id":"` +
			approval.GetMessageBlockId() + `","tool_name":"edit_file","arguments_fingerprint":"` +
			strings.Repeat("a", 64) + `","status":"claimed","created_at":"2026-01-01T00:00:00Z"}`
		if err := os.WriteFile(filepath.Join(legacyDir, approval.GetId()+".json"), []byte(legacyJournal), 0o600); err != nil {
			t.Fatalf("write legacy local journal: %v", err)
		}
		secondStateDir = sharedDir
	}

	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved legacy cutover")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}

	secondArgs := f.nodeArgs(sessionID, "legacy-cutover-second-"+uuid.NewString())
	secondArgs.stateDir = secondStateDir
	second := f.startNode(t, secondArgs)
	if err := second.wait(2 * time.Minute); err != nil {
		t.Fatalf("legacy cutover restarted node failed: %v\n%s", err, f.h.logTail(second.name))
	}

	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("legacy approval executed side effect: counter=%q, want unchanged %q", got, realE2EApprovalRestartBefore)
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
	assertApprovalRestartMessages(t, f, sessionID, "no Hub claim-protocol authority")
	final := f.h.readSessionState(sessionID, f.worktree)
	assertCompletedState(t, final)
	var remainingClaims int
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*) FROM approval_execution_claims WHERE approval_id = $1`, approval.GetId()).Scan(&remainingClaims); err != nil {
		t.Fatal(err)
	}
	if remainingClaims != 0 {
		t.Fatalf("legacy cutover execution created %d claim rows; want 0 (no auto-execution)", remainingClaims)
	}
}

// testApprovalOrdinaryHeadChangeCAS moves the conversation head while an
// ordinary in-process approval wait is parked, then resolves the approval. The
// node must treat head movement as a turn-aborting condition: no approved tool
// executes, no stale tool_result is published, no second model request is made,
// and the newer head remains authoritative (also guarded by Hub push CAS).
func testApprovalOrdinaryHeadChangeCAS(t *testing.T, f *e2eFixture) {
	counterPath := prepareApprovalRestartCounter(t, f)
	beforeToolCalls := f.stub.Count(stubKindApprovalRestartToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.newSession(t, "Approval ordinary head change CAS", realE2EApprovalRestartPrompt)

	node := f.startNode(t, f.nodeArgs(sessionID, "approval-head-cas"))
	approval := waitPendingApproval(t, f, sessionID)
	waitFor(t, 30*time.Second, 100*time.Millisecond, "lease released during ordinary approval wait", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.status == "waiting_approval" && state.leaseSessionID == nil, nil
	})

	// Move the authoritative branch head while the node is still blocked in
	// the ordinary approval wait.
	newHead := uuid.NewString()
	if _, err := f.h.adminPool.Exec(context.Background(), `
		INSERT INTO messages (id, session_id, workspace_id, parent_id, role, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, (SELECT head_message_id FROM sessions WHERE id=$2::uuid), 'user', 'completed')`,
		newHead, sessionID, f.boot.WorkspaceID); err != nil {
		t.Fatalf("insert moved head message: %v", err)
	}
	if _, err := f.h.adminPool.Exec(context.Background(),
		`UPDATE sessions SET head_message_id = $1::uuid WHERE id = $2::uuid`, newHead, sessionID); err != nil {
		t.Fatalf("move session head: %v", err)
	}

	resolved := resolveApprovalAfterRestart(t, f, approval.GetId(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "approved after head move")
	if resolved.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("resolved status = %s, want APPROVED", resolved.GetApproval().GetStatus())
	}
	if err := node.wait(2 * time.Minute); err == nil {
		t.Fatalf("node succeeded despite head moving during approval wait\n%s", f.h.logTail(node.name))
	}
	if got := readCounter(t, counterPath); got != realE2EApprovalRestartBefore {
		t.Fatalf("stale approval executed side effect after head move: counter=%q", got)
	}
	if got := f.stub.Count(stubKindApprovalRestartToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call model requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 0 {
		t.Fatalf("post-tool model requests = %d, want 0 after turn-aborting head move", got)
	}
	messages := listMessages(t, f.clients.hub, sessionID)
	for _, msg := range messages {
		if msg.GetId() == newHead {
			continue
		}
		for _, block := range msg.GetBlocks() {
			if block.GetBlockType() == hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT {
				t.Fatalf("stale tool_result published after head move: %+v", block)
			}
		}
	}
	// Newer head must remain preserved: no message published onto the old
	// assistant parent overwrote it.
	var headID string
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT head_message_id::text FROM sessions WHERE id=$1`, sessionID).Scan(&headID); err != nil {
		t.Fatal(err)
	}
	if headID != newHead {
		t.Fatalf("session head = %s, want moved head %s preserved", headID, newHead)
	}
	// No execution claim was made for the obsolete branch head.
	var claimStatus string
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT status FROM approval_execution_claims WHERE approval_id=$1`, approval.GetId()).Scan(&claimStatus); err != nil {
		t.Fatal(err)
	}
	if claimStatus != "authorized" {
		t.Fatalf("claim status = %q, want authorized (no execution claim after abort)", claimStatus)
	}
}
