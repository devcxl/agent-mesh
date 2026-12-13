package real_e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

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
