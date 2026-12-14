package real_e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

type builtinMessageSummary struct {
	roles       []hubv1.MessageRole
	toolUses    []string
	toolResults []string
	finalText   string
}

func summarizeBuiltinMessages(t *testing.T, messages []*hubv1.SessionMessage) builtinMessageSummary {
	t.Helper()
	var out builtinMessageSummary
	for _, msg := range messages {
		out.roles = append(out.roles, msg.GetRole())
		for _, block := range msg.GetBlocks() {
			switch block.GetBlockType() {
			case hubv1.BlockType_BLOCK_TYPE_TOOL_USE:
				out.toolUses = append(out.toolUses, block.GetPayloadJson())
			case hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				out.toolResults = append(out.toolResults, block.GetContent())
			case hubv1.BlockType_BLOCK_TYPE_TEXT:
				if msg.GetRole() == hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT && block.GetContent() == realE2EReply {
					out.finalText = block.GetContent()
				}
			}
		}
	}
	return out
}

func (f *e2eFixture) seedAgent(t *testing.T, label string) string {
	t.Helper()
	id := uuid.NewString()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO agents (id, workspace_id, name, model_id, is_default)
		VALUES ($1, $2, $3, $4, false)`,
		id, f.boot.WorkspaceID, label+"-"+id[:8], f.modelID); err != nil {
		t.Fatalf("seed agent %s: %v", label, err)
	}
	return id
}

func (f *e2eFixture) grantBuiltinTool(t *testing.T, agentID, builtinKey, approvalPolicy string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var toolID string
	if err := f.h.adminPool.QueryRow(ctx, `SELECT id FROM tools WHERE builtin_key = $1`, builtinKey).Scan(&toolID); err != nil {
		t.Fatalf("lookup builtin tool %s: %v", builtinKey, err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO agent_tools (agent_id, tool_id, approval_policy)
		VALUES ($1, $2, $3)
		ON CONFLICT (agent_id, tool_id) DO UPDATE SET approval_policy = EXCLUDED.approval_policy`,
		agentID, toolID, approvalPolicy); err != nil {
		t.Fatalf("grant builtin %s to agent %s: %v", builtinKey, agentID, err)
	}
}

func (f *e2eFixture) createTaskForAgent(t *testing.T, agentID, title, description string) string {
	t.Helper()
	resp, err := f.clients.board.CreateTask(context.Background(), connect.NewRequest(&taskv1.CreateTaskRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		ColumnId:          firstColumnID(t, f.clients, f.boot.WorkspaceID),
		Title:             title,
		Description:       description,
		AssigneeAgentId:   agentID,
		WorktreeId:        f.worktree,
		PreferredDeviceId: f.device.DeviceID,
		IdempotencyKey:    "builtin-e2e-task-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := resp.Msg.GetTask().GetId()
	if _, err := uuid.Parse(taskID); err != nil {
		t.Fatalf("invalid task id %q: %v", taskID, err)
	}
	return taskID
}

func (f *e2eFixture) setTaskDescription(t *testing.T, taskID, description string) {
	t.Helper()
	_, err := f.clients.board.UpdateTask(context.Background(), connect.NewRequest(&taskv1.UpdateTaskRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		TaskId:         taskID,
		Description:    &description,
		IdempotencyKey: "builtin-e2e-desc-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("UpdateTask description %s: %v", taskID, err)
	}
}

func (f *e2eFixture) startSessionForAgent(t *testing.T, taskID, agentID string) string {
	t.Helper()
	resp, err := f.clients.board.StartTaskSession(context.Background(), connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		TaskId:            taskID,
		AgentId:           agentID,
		WorktreeId:        f.worktree,
		PreferredDeviceId: f.device.DeviceID,
		IdempotencyKey:    "builtin-e2e-start-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if resp.Msg.GetQueued() {
		t.Fatalf("StartTaskSession queued unexpectedly: %s", resp.Msg.GetQueueReason())
	}
	return resp.Msg.GetSessionId()
}

func (f *e2eFixture) taskTitle(t *testing.T, taskID string) string {
	t.Helper()
	var title string
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT title FROM tasks WHERE id = $1`, taskID).Scan(&title); err != nil {
		t.Fatalf("read task %s title: %v", taskID, err)
	}
	return title
}

func (f *e2eFixture) taskUpdatedEventCount(t *testing.T, taskID string) int {
	t.Helper()
	var count int
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*) FROM task_events WHERE task_id = $1 AND event_type = 'updated'`, taskID).Scan(&count); err != nil {
		t.Fatalf("count task %s updated events: %v", taskID, err)
	}
	return count
}

func (f *e2eFixture) builtinIdempotencyRowCount(t *testing.T, sessionID, builtinKey string) int {
	t.Helper()
	var count int
	if err := f.h.adminPool.QueryRow(context.Background(), `
		SELECT count(*) FROM hub_idempotency_keys
		WHERE workspace_id = $1 AND operation = $2 AND idempotency_key LIKE $3`,
		f.boot.WorkspaceID, "builtin:"+builtinKey, "builtin:"+sessionID+":%").Scan(&count); err != nil {
		t.Fatalf("count builtin idempotency rows: %v", err)
	}
	return count
}

func assertBuiltinSessionCompleted(t *testing.T, f *e2eFixture, sessionID string) {
	t.Helper()
	state := f.h.readSessionState(sessionID, f.worktree)
	if state.status != "completed" {
		t.Fatalf("session %s status = %s, want completed", sessionID, state.status)
	}
	if state.leaseSessionID != nil || state.leaseExpiresAt != nil {
		t.Fatalf("worktree lease still held for %s: session=%v expires=%v",
			sessionID, uuidPtr(state.leaseSessionID), state.leaseExpiresAt)
	}
	if state.assistantCount != 2 {
		t.Fatalf("session %s assistant messages = %d, want tool_use + final reply", sessionID, state.assistantCount)
	}
	if state.textContent != realE2EReply {
		t.Fatalf("session %s final assistant text = %q, want %q", sessionID, state.textContent, realE2EReply)
	}
}

func assertBuiltinTurnMessages(t *testing.T, f *e2eFixture, sessionID, toolName, resultNeedle string) builtinMessageSummary {
	t.Helper()
	messages := listMessages(t, f.clients.hub, sessionID)
	assertRoles(t, messages, []hubv1.MessageRole{
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		hubv1.MessageRole_MESSAGE_ROLE_TOOL,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	})
	summary := summarizeBuiltinMessages(t, messages)
	if len(summary.toolUses) != 1 || !strings.Contains(summary.toolUses[0], toolName) {
		t.Fatalf("tool_use blocks = %v, want exactly one %s", summary.toolUses, toolName)
	}
	if len(summary.toolResults) != 1 || !strings.Contains(summary.toolResults[0], resultNeedle) {
		t.Fatalf("tool_result blocks = %v, want one containing %q", summary.toolResults, resultNeedle)
	}
	if summary.finalText != realE2EReply {
		t.Fatalf("final assistant text = %q, want %q", summary.finalText, realE2EReply)
	}
	return summary
}

// testBuiltinControlTools proves Hub BuiltinToolService is wired into the real
// agent-node model tool surface: discovery is scoped per agent grant, execution
// carries session/block/fencing/idempotency context, mutations happen exactly
// once, denied tools fail closed without mutation, approval-gated builtins use
// the existing approval pause/resume path, and local tools keep working.
func testBuiltinControlTools(t *testing.T, f *e2eFixture) {
	// --- authorized auto task_update ---
	authAgent := f.seedAgent(t, "builtin-auth")
	f.grantBuiltinTool(t, authAgent, "task_update", "auto")
	authTask := f.createTaskForAgent(t, authAgent, "Builtin auth original title", "placeholder")
	f.setTaskDescription(t, authTask, realE2EBuiltinAuthPromptPrefix+authTask)
	updatesBefore := f.taskUpdatedEventCount(t, authTask)
	authSession := f.startSessionForAgent(t, authTask, authAgent)
	beforeAuth := f.stub.Count(stubKindBuiltinToolCall)

	authNode := f.startNode(t, f.nodeArgs(authSession, "builtin-auth"))
	if err := authNode.wait(2 * time.Minute); err != nil {
		t.Fatalf("authorized builtin node failed: %v\n%s", err, f.h.logTail("agent-node-builtin-auth"))
	}
	if got := f.stub.Count(stubKindBuiltinToolCall) - beforeAuth; got != 1 {
		t.Fatalf("authorized builtin model tool-call requests = %d, want 1 (stub error: %s)",
			got, f.stub.LastError())
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected authorized builtin request: %s", err)
	}
	if got := f.taskTitle(t, authTask); got != builtinUpdatedTitle(authTask) {
		t.Fatalf("task title = %q, want %q", got, builtinUpdatedTitle(authTask))
	}
	if got := f.taskUpdatedEventCount(t, authTask) - updatesBefore; got != 1 {
		t.Fatalf("task updated events delta = %d, want exactly 1", got)
	}
	if got := f.builtinIdempotencyRowCount(t, authSession, "task_update"); got != 1 {
		t.Fatalf("hub idempotency rows for task_update = %d, want 1", got)
	}
	assertBuiltinTurnMessages(t, f, authSession, "task_update", builtinUpdatedTitle(authTask))
	assertBuiltinSessionCompleted(t, f, authSession)

	// --- local tool still works alongside merged control-plane tools ---
	localTask := f.createTaskForAgent(t, authAgent, "Builtin local tool task", realE2EBuiltinLocalPrompt)
	localSession := f.startSessionForAgent(t, localTask, authAgent)
	beforeLocal := f.stub.Count(stubKindBuiltinLocalToolCall)
	localNode := f.startNode(t, f.nodeArgs(localSession, "builtin-local"))
	if err := localNode.wait(2 * time.Minute); err != nil {
		t.Fatalf("local tool node failed: %v\n%s", err, f.h.logTail("agent-node-builtin-local"))
	}
	if got := f.stub.Count(stubKindBuiltinLocalToolCall) - beforeLocal; got != 1 {
		t.Fatalf("local tool-call requests = %d, want 1 (stub error: %s)", got, f.stub.LastError())
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected local-tool request: %s", err)
	}
	assertBuiltinTurnMessages(t, f, localSession, "read_file", "# Real E2E fixture")
	assertBuiltinSessionCompleted(t, f, localSession)

	// --- denied built-in fails closed with no mutation ---
	deniedAgent := f.seedAgent(t, "builtin-denied")
	f.grantBuiltinTool(t, deniedAgent, "task_update", "deny")
	deniedTask := f.createTaskForAgent(t, deniedAgent, "Builtin denied original title", "placeholder")
	f.setTaskDescription(t, deniedTask, realE2EBuiltinDeniedPromptPrefix+deniedTask)
	deniedUpdatesBefore := f.taskUpdatedEventCount(t, deniedTask)
	deniedSession := f.startSessionForAgent(t, deniedTask, deniedAgent)
	beforeDenied := f.stub.Count(stubKindBuiltinDeniedToolCall)

	deniedNode := f.startNode(t, f.nodeArgs(deniedSession, "builtin-denied"))
	if err := deniedNode.wait(2 * time.Minute); err != nil {
		t.Fatalf("denied builtin node failed: %v\n%s", err, f.h.logTail("agent-node-builtin-denied"))
	}
	if got := f.stub.Count(stubKindBuiltinDeniedToolCall) - beforeDenied; got != 1 {
		t.Fatalf("denied builtin tool-call requests = %d, want 1 (stub error: %s)", got, f.stub.LastError())
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected denied builtin request: %s", err)
	}
	if got := f.taskTitle(t, deniedTask); got != "Builtin denied original title" {
		t.Fatalf("denied builtin mutated task title to %q", got)
	}
	if got := f.taskUpdatedEventCount(t, deniedTask) - deniedUpdatesBefore; got != 0 {
		t.Fatalf("denied builtin added %d updated events, want 0", got)
	}
	if got := f.builtinIdempotencyRowCount(t, deniedSession, "task_update"); got != 0 {
		t.Fatalf("denied builtin wrote %d idempotency rows, want 0", got)
	}
	deniedSummary := assertBuiltinTurnMessages(t, f, deniedSession, "task_update", "denied by policy")
	if !strings.Contains(deniedSummary.toolResults[0], "unavailable_tool") {
		t.Fatalf("denied tool_result = %q, want deterministic unavailable_tool error", deniedSummary.toolResults[0])
	}
	assertBuiltinSessionCompleted(t, f, deniedSession)

	// --- approval-required built-in uses pause/resume and single-use approval ---
	approvalAgent := f.seedAgent(t, "builtin-approval")
	f.grantBuiltinTool(t, approvalAgent, "task_update", "require_approval")
	approvalTask := f.createTaskForAgent(t, approvalAgent, "Builtin approval original title", "placeholder")
	f.setTaskDescription(t, approvalTask, realE2EBuiltinApprovalPromptPrefix+approvalTask)
	approvalUpdatesBefore := f.taskUpdatedEventCount(t, approvalTask)
	approvalSession := f.startSessionForAgent(t, approvalTask, approvalAgent)
	beforeApproval := f.stub.Count(stubKindBuiltinApprovalToolCall)

	approvalNode := f.startNode(t, f.nodeArgs(approvalSession, "builtin-approval"))
	approval := waitPendingBuiltinApproval(t, f, approvalSession, approvalTask)
	if got := f.taskTitle(t, approvalTask); got != "Builtin approval original title" {
		t.Fatalf("approval-gated builtin executed before decision: %q", got)
	}

	resolved, err := f.clients.approvals.ResolveApproval(context.Background(), connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		ApprovalId:     approval.GetId(),
		Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		DecisionNote:   "approved builtin by real e2e",
		IdempotencyKey: "builtin-e2e-approve-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("ResolveApproval builtin: %v", err)
	}
	if !resolved.Msg.GetWonCas() {
		t.Fatal("ResolveApproval builtin did not win CAS")
	}
	if err := approvalNode.wait(2 * time.Minute); err != nil {
		t.Fatalf("approval builtin node failed: %v\n%s", err, f.h.logTail("agent-node-builtin-approval"))
	}
	if got := f.stub.Count(stubKindBuiltinApprovalToolCall) - beforeApproval; got != 1 {
		t.Fatalf("approval builtin tool-call requests = %d, want 1 (stub error: %s)",
			got, f.stub.LastError())
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected approval builtin request: %s", err)
	}
	if got := f.taskTitle(t, approvalTask); got != builtinUpdatedTitle(approvalTask) {
		t.Fatalf("approval task title = %q, want %q", got, builtinUpdatedTitle(approvalTask))
	}
	if got := f.taskUpdatedEventCount(t, approvalTask) - approvalUpdatesBefore; got != 1 {
		t.Fatalf("approval task updated events delta = %d, want 1", got)
	}
	if got := f.builtinIdempotencyRowCount(t, approvalSession, "task_update"); got != 1 {
		t.Fatalf("approval builtin idempotency rows = %d, want 1", got)
	}
	assertBuiltinTurnMessages(t, f, approvalSession, "task_update", builtinUpdatedTitle(approvalTask))
	assertBuiltinSessionCompleted(t, f, approvalSession)

	finalApproval, err := f.clients.approvals.GetApproval(context.Background(), connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  approval.GetId(),
		WorkspaceId: &f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("GetApproval after builtin execute: %v", err)
	}
	if finalApproval.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("builtin approval status = %s, want APPROVED", finalApproval.Msg.GetApproval().GetStatus())
	}
}

func waitPendingBuiltinApproval(t *testing.T, f *e2eFixture, sessionID, taskID string) *hubv1.ToolApproval {
	t.Helper()
	wsID := f.boot.WorkspaceID
	session := sessionID
	var approval *hubv1.ToolApproval
	waitFor(t, 90*time.Second, 250*time.Millisecond, "pending task_update approval for "+sessionID, func() (bool, error) {
		resp, err := f.clients.approvals.ListPendingApprovals(context.Background(), connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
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
	if approval.GetToolName() != "task_update" {
		t.Fatalf("pending builtin approval tool = %q, want task_update", approval.GetToolName())
	}
	if approval.GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING {
		t.Fatalf("pending builtin approval status = %s, want PENDING", approval.GetStatus())
	}
	if approval.GetMessageBlockId() == "" || !strings.Contains(approval.GetArgumentsSnapshotJson(), taskID) {
		t.Fatalf("pending builtin approval missing block/task args: %+v", approval)
	}
	return approval
}
