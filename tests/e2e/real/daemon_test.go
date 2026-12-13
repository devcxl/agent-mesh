package real_e2e

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// testDaemonQueuedTaskAndFollowUp proves the resident discovery lane with no
// preconfigured session: the daemon claims a queued task, persists the task
// instruction through the model stub, parks the session in waiting_input, then
// discovers and runs a public follow-up without any manual node start.
func testDaemonQueuedTaskAndFollowUp(t *testing.T, f *e2eFixture) {
	beforeText := f.stub.Count(stubKindText)
	_, sessionID := f.queueTaskSession(t, f.worktree, "Daemon queued task", realE2EPrompt)
	args := f.daemonArgs("queued", 2)
	node := f.startNode(t, args)

	waitForAssistantCount(t, f, sessionID, 1)
	state := f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	messages := listMessages(t, f.clients.hub, sessionID)
	assertRoles(t, messages, []hubv1.MessageRole{
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	})
	if got := messageText(messages[0]); got != realE2EPrompt {
		t.Fatalf("persisted instruction = %q, want %q", got, realE2EPrompt)
	}
	if got := messageText(messages[1]); got != realE2EReply {
		t.Fatalf("turn 1 assistant text = %q, want %q", got, realE2EReply)
	}
	if got := f.stub.Count(stubKindText) - beforeText; got != 1 {
		t.Fatalf("model stub saw %d text requests after the first turn, want 1 (stub error: %s)",
			got, f.stub.LastError())
	}

	// A public append queues a pending turn; the same daemon must discover it,
	// re-acquire the lease and run the next turn on the existing branch.
	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	followUpID := appendFollowUp(t, public.hub, f, sessionID, "real-e2e-daemon-follow-"+uuid.NewString(),
		[]*hubv1.MessageBlockInput{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Content: realE2EFollowPrompt}})
	waitForAssistantCount(t, f, sessionID, 2)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))

	messages = listMessages(t, f.clients.hub, sessionID)
	assertRoles(t, messages, []hubv1.MessageRole{
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	})
	if messages[2].GetId() != followUpID {
		t.Fatalf("follow-up message = %s, want %s", messages[2].GetId(), followUpID)
	}
	if got := messageText(messages[2]); got != realE2EFollowPrompt {
		t.Fatalf("follow-up text = %q", got)
	}
	if got := messageText(messages[3]); got != realE2EFollowReply {
		t.Fatalf("turn 2 assistant text = %q, want %q", got, realE2EFollowReply)
	}
	if got := f.stub.Count(stubKindText) - beforeText; got != 2 {
		t.Fatalf("model stub saw %d text requests after the follow-up, want 2 (stub error: %s)",
			got, f.stub.LastError())
	}
	userIDs := map[string]bool{}
	for _, message := range messages {
		if message.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER {
			continue
		}
		if userIDs[message.GetId()] {
			t.Fatalf("duplicate user message %s", message.GetId())
		}
		userIDs[message.GetId()] = true
	}
	if len(userIDs) != 2 {
		t.Fatalf("user messages = %d, want 2: %s", len(userIDs), messageSummary(messages))
	}

	// The daemon-local status service reports the aggregate state and the
	// parked session over the real Unix socket, authenticated by its token file.
	status := readDaemonStatus(t, args.stateDir, node)
	if state, _ := status["state"].(string); state != "running" && state != "discovering" {
		t.Fatalf("daemon status state = %q", status["state"])
	}
	if maxSessions, _ := status["max_sessions"].(float64); int(maxSessions) != 2 {
		t.Fatalf("daemon status max_sessions = %v, want 2", status["max_sessions"])
	}
	sessions, _ := status["sessions"].([]any)
	found := false
	for _, raw := range sessions {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if entry["session_id"] == sessionID && entry["state"] == "parked" {
			found = true
		}
	}
	if !found {
		t.Fatalf("daemon status sessions = %v, want parked %s", sessions, sessionID)
	}

	log := f.h.logTail(node.name)
	if !strings.Contains(log, "daemon claimed queued session") {
		t.Fatalf("daemon log does not record the queued claim:\n%s", log)
	}
	if !strings.Contains(log, "parked session in waiting_input") {
		t.Fatalf("daemon log does not record the parked session:\n%s", log)
	}
	if err := node.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("daemon did not exit cleanly: %v\n%s", err, f.h.logTail(node.name))
	}
}

// testDaemonMultiSession proves one daemon runs two task sessions on two
// worktrees while the Hub workspace capacity limit only allows one active slot,
// and that each transcript keeps its own instruction and reply.
func testDaemonMultiSession(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	// Other subtests can leave an active DB-seeded session behind. Budget exactly
	// one slot on top of that so the daemon may run one task at a time and prove
	// the Hub capacity gate without being starved.
	var activeSessions int
	if err := f.h.adminPool.QueryRow(ctx, `
		SELECT count(*)::int FROM sessions
		WHERE workspace_id = $1 AND status IN ('active', 'waiting_approval', 'paused')`,
		uuid.MustParse(f.boot.WorkspaceID)).Scan(&activeSessions); err != nil {
		t.Fatalf("count active sessions: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx,
		`UPDATE workspaces SET max_concurrent_sessions = $2 WHERE id = $1`,
		uuid.MustParse(f.boot.WorkspaceID), activeSessions+1); err != nil {
		t.Fatalf("set workspace capacity: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.h.adminPool.Exec(context.Background(),
			`UPDATE workspaces SET max_concurrent_sessions = 4 WHERE id = $1`,
			uuid.MustParse(f.boot.WorkspaceID))
	})

	beforeText := f.stub.Count(stubKindText)
	// The shared model stub routes by the canonical prompt prefix, so the two
	// tasks differ only by an appended marker the test asserts on.
	promptA := realE2EPrompt + " TASK-A"
	promptB := realE2EPrompt + " TASK-B"
	_, sessionA := f.queueTaskSession(t, f.worktree, "Daemon multi A", promptA)
	_, sessionB := f.queueTaskSession(t, f.worktree2, "Daemon multi B", promptB)

	node := f.startNode(t, f.daemonArgs("multi", 2))
	waitForAssistantCount(t, f, sessionA, 1)
	waitForAssistantCount(t, f, sessionB, 1)

	assertSessionInstruction := func(sessionID, wantPrompt string) *hubv1.SessionMessage {
		t.Helper()
		assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))
		messages := listMessages(t, f.clients.hub, sessionID)
		assertRoles(t, messages, []hubv1.MessageRole{
			hubv1.MessageRole_MESSAGE_ROLE_USER,
			hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		})
		if got := messageText(messages[0]); got != wantPrompt {
			t.Fatalf("session %s instruction = %q, want %q", sessionID, got, wantPrompt)
		}
		if got := messageText(messages[1]); got != realE2EReply {
			t.Fatalf("session %s reply = %q, want %q", sessionID, got, realE2EReply)
		}
		return messages[1]
	}
	replyA := assertSessionInstruction(sessionA, promptA)
	replyB := assertSessionInstruction(sessionB, promptB)
	if replyA.GetId() == replyB.GetId() {
		t.Fatal("two sessions shared one assistant message id")
	}
	if got := f.stub.Count(stubKindText) - beforeText; got != 2 {
		t.Fatalf("model stub saw %d text requests, want 2 (stub error: %s)", got, f.stub.LastError())
	}
	if err := node.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("daemon did not exit cleanly: %v\n%s", err, f.h.logTail(node.name))
	}
}

// testDaemonRestartPendingTurn proves a clean daemon restart while the session
// is idle: a follow-up appended in the gap runs once after restart and does not
// duplicate the user message or the turn.
func testDaemonRestartPendingTurn(t *testing.T, f *e2eFixture) {
	beforeText := f.stub.Count(stubKindText)
	_, sessionID := f.queueTaskSession(t, f.worktree, "Daemon restart task", realE2EPrompt)
	args := f.daemonArgs("restart", 1)
	first := f.startNode(t, args)
	waitForAssistantCount(t, f, sessionID, 1)
	if err := first.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("first daemon did not exit cleanly: %v\n%s", err, f.h.logTail(first.name))
	}
	assertNoPendingTurn(t, f, sessionID)

	// Append while no daemon is running. The pending turn must survive the gap.
	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	appendFollowUp(t, public.hub, f, sessionID, "real-e2e-daemon-restart-"+uuid.NewString(),
		[]*hubv1.MessageBlockInput{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Content: realE2EFollowPrompt}})

	second := f.startNode(t, args)
	waitForAssistantCount(t, f, sessionID, 2)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))
	messages := listMessages(t, f.clients.hub, sessionID)
	if len(messages) != 4 {
		t.Fatalf("message count after restart = %d, want 4: %s", len(messages), messageSummary(messages))
	}
	if got := messageText(messages[3]); got != realE2EFollowReply {
		t.Fatalf("follow-up reply after restart = %q, want %q", got, realE2EFollowReply)
	}
	users := map[string]bool{}
	for _, message := range messages {
		if message.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER {
			continue
		}
		if users[message.GetId()] {
			t.Fatalf("duplicate user message after restart: %s", message.GetId())
		}
		users[message.GetId()] = true
	}
	if len(users) != 2 {
		t.Fatalf("user messages after restart = %d, want 2: %s", len(users), messageSummary(messages))
	}
	if got := f.stub.Count(stubKindText) - beforeText; got != 2 {
		t.Fatalf("model stub saw %d text requests, want 2 after restart (stub error: %s)", got, f.stub.LastError())
	}
	if err := second.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("second daemon did not exit cleanly: %v\n%s", err, f.h.logTail(second.name))
	}
}

// readDaemonStatus calls GET /v1/status over the daemon's Unix socket using the
// token written into its state dir.
func readDaemonStatus(t *testing.T, stateDir string, node *managedProcess) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "local-service-daemon.token"))
	if err != nil {
		t.Fatalf("read daemon token: %v", err)
	}
	token := strings.TrimSpace(string(data))
	socket := nodeSocketPath(t, node)
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "http://agent-node/v1/status", nil)
	if err != nil {
		t.Fatalf("build status request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("daemon status request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("daemon status = %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode daemon status: %v", err)
	}
	return out
}

func nodeSocketPath(t *testing.T, node *managedProcess) string {
	t.Helper()
	for i, arg := range node.cmd.Args {
		if arg == "--socket" && i+1 < len(node.cmd.Args) {
			return node.cmd.Args[i+1]
		}
	}
	t.Fatalf("node args have no --socket: %v", node.cmd.Args)
	return ""
}

// testDaemonApproval proves a human approval inside a daemon turn: the worker
// releases the Hub lease while waiting, re-acquires it after the decision, then
// executes the write, finishes the turn, and parks the session in waiting_input.
func testDaemonApproval(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	beforeToolCalls := f.stub.Count(stubKindToolCall)
	beforePostTool := f.stub.Count(stubKindPostToolText)
	_, sessionID := f.queueTaskSession(t, f.worktree, "Daemon approval task", realE2EApprovalPrompt)
	t.Cleanup(func() { _ = os.Remove(filepath.Join(f.repoDir, realE2EApprovalPath)) })
	node := f.startNode(t, f.daemonArgs("approval", 1))

	var approval *hubv1.ToolApproval
	wsID := f.boot.WorkspaceID
	session := sessionID
	waitFor(t, 90*time.Second, 250*time.Millisecond, "daemon pending write_file approval", func() (bool, error) {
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
	if _, err := f.clients.approvals.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		ApprovalId:     approval.GetId(),
		Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		DecisionNote:   "approved by daemon e2e",
		IdempotencyKey: "real-e2e-daemon-approve-" + uuid.NewString(),
	})); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}

	waitForAssistantCount(t, f, sessionID, 1)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))
	if got := f.stub.Count(stubKindToolCall) - beforeToolCalls; got != 1 {
		t.Fatalf("approval tool-call requests = %d, want 1", got)
	}
	if got := f.stub.Count(stubKindPostToolText) - beforePostTool; got != 1 {
		t.Fatalf("post-tool model requests = %d, want 1 (daemon did not resume)", got)
	}
	data, err := os.ReadFile(filepath.Join(f.repoDir, realE2EApprovalPath))
	if err != nil {
		t.Fatalf("read approved write: %v", err)
	}
	if string(data) != realE2EApprovalContent {
		t.Fatalf("approved file content = %q, want %q", data, realE2EApprovalContent)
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
		t.Fatalf("persisted branch missing tool_use/tool_result (use=%v result=%v)", sawToolUse, sawToolResult)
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
	if err := node.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("daemon did not exit cleanly: %v\n%s", err, f.h.logTail(node.name))
	}
}
