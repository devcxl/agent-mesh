package hubclient

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/testhub"
)

const e2eWait = 5 * time.Second

// TestHubClientAgainstInProcessHub exercises the desktop client end to end
// against a real in-process Hub backed by PostgreSQL: login/refresh, board
// fetch, session creation, SSE snapshot/delta/resume, approvals, and checkpoint
// restore. It skips when DATABASE_URL is unset.
func TestHubClientAgainstInProcessHub(t *testing.T) {
	hub := testhub.New(t, testhub.Options{})
	ws := hub.Bootstrap.WorkspaceID.String()

	store := &MemoryTokenStore{}
	// Use a non-UUID fingerprint, matching the desktop's local install id, to
	// cover the legacy-compatible login path against the real Hub.
	fingerprint := "desktop-e2e-" + uuid.NewString()
	client, err := New(Config{
		BaseURL:    hub.PublicURL,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
		Store:      store,
		DeviceID:   fingerprint,
	})
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	// Node control RPCs (PushMessageBlocks, SessionFinish) are internal-plane only;
	// the desktop shell gets them through the WSS tunnel. The E2E talks to the
	// internal plane directly with a second client sharing the token store.
	control, err := New(Config{
		BaseURL:    hub.InternalURL,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
		Store:      store,
	})
	if err != nil {
		t.Fatalf("hubclient.New(internal): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Login + refresh.
	tokens, err := client.LoginLocal(ctx, hub.OwnerEmail, hub.OwnerPassword)
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" {
		t.Fatal("LoginLocal returned incomplete tokens")
	}
	if _, err := uuid.Parse(tokens.DeviceID); err != nil {
		t.Fatalf("LoginLocal did not persist the Hub device UUID %q: %v", tokens.DeviceID, err)
	}
	if client.DeviceID() != tokens.DeviceID {
		t.Fatalf("DeviceID() = %q, want %q", client.DeviceID(), tokens.DeviceID)
	}
	if client.Fingerprint() != fingerprint {
		t.Fatalf("Fingerprint() = %q, want %q", client.Fingerprint(), fingerprint)
	}
	if !client.Authenticated() {
		t.Fatal("client reports unauthenticated after login")
	}
	refreshed, err := client.RefreshNow(ctx)
	if err != nil {
		t.Fatalf("RefreshNow: %v", err)
	}
	if refreshed.AccessToken == "" {
		t.Fatal("RefreshNow returned an empty access token")
	}
	if err := control.Load(ctx); err != nil {
		t.Fatalf("control.Load after refresh: %v", err)
	}
	if _, err := client.Me(ctx); err != nil {
		t.Fatalf("Me: %v", err)
	}
	workspaces, err := client.ListWorkspaces(ctx)
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	if !hasWorkspace(workspaces, ws) {
		t.Fatalf("ListWorkspaces did not include %s", ws)
	}

	// 2. Board fetch + task create/move.
	board, err := client.FetchBoard(ctx, ws)
	if err != nil {
		t.Fatalf("FetchBoard: %v", err)
	}
	if len(board.Columns) < 2 {
		t.Fatalf("board has %d columns, want >= 2", len(board.Columns))
	}
	task, err := client.CreateTask(ctx, CreateTaskInput{
		WorkspaceID:    ws,
		ColumnID:       board.Columns[0].ID,
		Title:          "Desktop E2E task",
		IdempotencyKey: "desktop-e2e-create",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	moved, err := client.MoveTask(ctx, ws, task.ID, board.Columns[1].ID, "", false, "desktop-e2e-move")
	if err != nil {
		t.Fatalf("MoveTask: %v", err)
	}
	if moved.Task.ColumnID != board.Columns[1].ID {
		t.Fatalf("MoveTask column = %s, want %s", moved.Task.ColumnID, board.Columns[1].ID)
	}

	// 3. Start a session and open the SSE session stream.
	started, err := client.StartTaskSession(ctx, ws, task.ID, hub.AgentID.String(), "", "", "5.000000", "desktop-e2e-start", "", "")
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if started.SessionID == "" {
		t.Fatal("StartTaskSession returned empty session id")
	}
	events := make(chan SessionEvent, 128)

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	go func() {
		_ = client.StreamSessionEvents(streamCtx, started.SessionID, "", StreamConfig{MaxAttempts: 1}, SessionEventHandlers{
			OnEvent: func(e SessionEvent) { send(events, e) },
		})
	}()

	snapEvent := recvSessionEvent(t, events, func(e SessionEvent) bool { return e.Kind == SessionEventSnapshot })
	if snapEvent.Snapshot == nil {
		t.Fatalf("snapshot event has no snapshot payload")
	}
	snap := *snapEvent.Snapshot
	if snap.SessionID != started.SessionID {
		t.Fatalf("snapshot session = %s, want %s", snap.SessionID, started.SessionID)
	}

	userMsgID := uuid.NewString()
	push := pushDesktopBlocks(t, ctx, control, ws, started.SessionID, "desktop-e2e-push-user", []*hubv1.MessageBlockInput{{
		MessageId:     userMsgID,
		SeqIndex:      0,
		BlockType:     hubv1.BlockType_BLOCK_TYPE_TEXT,
		Content:       "hello from desktop e2e",
		IsFinal:       true,
		MessageRole:   hubv1.MessageRole_MESSAGE_ROLE_USER,
		MessageStatus: hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
	}})
	if push.GetAcceptedCount() != 1 {
		t.Fatalf("accepted blocks = %d, want 1", push.GetAcceptedCount())
	}
	deltaEvent := recvSessionEvent(t, events, func(e SessionEvent) bool {
		return e.Kind == SessionEventBlockDelta && e.Delta != nil && e.Delta.MessageID == userMsgID
	})
	if deltaEvent.Delta.MessageID != userMsgID {
		t.Fatalf("delta message = %s, want %s", deltaEvent.Delta.MessageID, userMsgID)
	}
	lastCursor := deltaEvent.EventID
	if lastCursor == "" {
		t.Fatal("empty stream cursor")
	}

	// 4. Resume from the cursor after a simulated disconnect.
	streamCancel()
	missedMsgID := uuid.NewString()
	pushDesktopBlocks(t, ctx, control, ws, started.SessionID, "desktop-e2e-push-missed", []*hubv1.MessageBlockInput{{
		MessageId:       missedMsgID,
		SeqIndex:        0,
		BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
		Content:         "sent while offline",
		IsFinal:         true,
		MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		ParentMessageId: userMsgID,
	}})

	resumedCtx, resumedCancel := context.WithCancel(ctx)
	defer resumedCancel()
	resumedDeltas := make(chan SessionBlockDelta, 32)
	resumedStatuses := make(chan SessionStatusEvent, 32)
	resumedSnapshots := make(chan SessionSnapshot, 4)
	go func() {
		_ = client.StreamSession(resumedCtx, started.SessionID, lastCursor, StreamConfig{MaxAttempts: 1}, SessionHandlers{
			OnSnapshot:   func(s SessionSnapshot) { send(resumedSnapshots, s) },
			OnBlockDelta: func(d SessionBlockDelta) { send(resumedDeltas, d) },
			OnStatus:     func(s SessionStatusEvent) { send(resumedStatuses, s) },
		})
	}()
	replayed := recv(t, resumedDeltas, "replayed delta")
	if replayed.MessageID != missedMsgID {
		t.Fatalf("replayed delta message = %s, want %s", replayed.MessageID, missedMsgID)
	}
	select {
	case s := <-resumedSnapshots:
		t.Fatalf("resumed stream sent a snapshot (%s) instead of replaying", s.SessionID)
	default:
	}

	// 5. Approvals: create batch, list pending, resolve approved + modified.
	toolMsgID := uuid.NewString()
	toolPush := pushDesktopBlocks(t, ctx, control, ws, started.SessionID, "desktop-e2e-push-tool", []*hubv1.MessageBlockInput{
		{
			MessageId:       toolMsgID,
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TOOL_USE,
			Content:         "echo hi",
			PayloadJson:     `{"tool_name":"bash","arguments":{"command":"echo hi"}}`,
			ToolCallId:      "desktop-call-1",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
			ParentMessageId: missedMsgID,
		},
		{
			MessageId:       toolMsgID,
			SeqIndex:        1,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TOOL_USE,
			Content:         "rm -rf build",
			PayloadJson:     `{"tool_name":"bash","arguments":{"command":"rm -rf build"}}`,
			ToolCallId:      "desktop-call-2",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
			ParentMessageId: missedMsgID,
		},
	})
	blockIDs := persistedBlockIDs(t, toolPush)
	recv(t, resumedDeltas, "tool delta")

	// Concurrent duplicate block pushes must execute exactly once: the loser
	// waits for the winner's claim and replays its recorded response.
	concurrentMsgID := uuid.NewString()
	type pushOutcome struct {
		resp *connect.Response[hubv1.PushMessageBlocksResponse]
		err  error
	}
	pushResults := make(chan pushOutcome, 2)
	var pushWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		pushWG.Add(1)
		go func() {
			defer pushWG.Done()
			req := desktopAuth(control, ws, &hubv1.PushMessageBlocksRequest{
				SessionId:      started.SessionID,
				IdempotencyKey: "desktop-e2e-push-concurrent",
				Blocks: []*hubv1.MessageBlockInput{{
					MessageId:       concurrentMsgID,
					SeqIndex:        0,
					BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
					Content:         "concurrent desktop duplicate",
					IsFinal:         true,
					MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
					MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
					ParentMessageId: missedMsgID,
				}},
			})
			resp, err := control.HubControlService().PushMessageBlocks(ctx, req)
			pushResults <- pushOutcome{resp: resp, err: err}
		}()
	}
	pushWG.Wait()
	close(pushResults)

	var concurrentBlockID string
	deduplicated := 0
	for out := range pushResults {
		if out.err != nil {
			t.Fatalf("concurrent same-key PushMessageBlocks: %v", out.err)
		}
		if out.resp.Msg.GetAcceptedCount() != 1 || len(out.resp.Msg.GetPersistedBlocks()) != 1 {
			t.Fatalf("concurrent push = %+v, want one accepted/persisted block", out.resp.Msg)
		}
		gotID := out.resp.Msg.GetPersistedBlocks()[0].GetBlockId()
		if concurrentBlockID == "" {
			concurrentBlockID = gotID
		} else if gotID != concurrentBlockID {
			t.Fatalf("concurrent persisted block id diverged: %s != %s", gotID, concurrentBlockID)
		}
		if out.resp.Msg.GetDeduplicated() {
			deduplicated++
		}
	}
	if deduplicated != 1 {
		t.Fatalf("concurrent push deduplicated outcomes = %d, want exactly 1", deduplicated)
	}
	var concurrentBlocks int
	if err := hub.SysPool.QueryRow(ctx,
		`SELECT count(*) FROM message_blocks WHERE message_id = $1`,
		concurrentMsgID).Scan(&concurrentBlocks); err != nil {
		t.Fatalf("count concurrent push blocks: %v", err)
	}
	if concurrentBlocks != 1 {
		t.Fatalf("concurrent same-key push persisted %d blocks, want 1", concurrentBlocks)
	}

	approvalTreeSHA := "89abcdef0123456789abcdef0123456789abcdef"
	approvalCP, err := client.CheckpointService().CreateCheckpoint(ctx, desktopAuth(client, ws, &hubv1.CreateCheckpointRequest{
		WorkspaceId:    ws,
		SessionId:      started.SessionID,
		MessageId:      userMsgID,
		Label:          "desktop-before-approval",
		GitTreeSha:     approvalTreeSHA,
		AgentStateJson: `{}`,
		IdempotencyKey: "desktop-e2e-approval-checkpoint",
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint for approval: %v", err)
	}
	approvalCheckpointID := approvalCP.Msg.GetCheckpoint().GetId()
	if approvalCheckpointID == "" {
		t.Fatal("CreateCheckpoint for approval returned empty id")
	}
	batchReq := desktopAuth(client, ws, &hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          ws,
		SessionId:            started.SessionID,
		CheckpointId:         approvalCheckpointID,
		ExpectedGitTreeSha:   approvalTreeSHA,
		ExpectedFencingToken: 0,
		TtlSeconds:           300,
		IdempotencyKey:       "desktop-e2e-approval-batch",
		Items: []*hubv1.ApprovalItemInput{
			{MessageBlockId: blockIDs[0], ToolName: "bash", ArgumentsSnapshotJson: `{"command":"echo hi"}`},
			{MessageBlockId: blockIDs[1], ToolName: "bash", ArgumentsSnapshotJson: `{"command":"rm -rf build"}`},
		},
	})
	batchResp, err := client.ApprovalService().CreateApprovalBatch(ctx, batchReq)
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	batchID := batchResp.Msg.GetApprovalBatchId()
	if len(batchResp.Msg.GetApprovals()) != 2 {
		t.Fatalf("approval batch size = %d, want 2", len(batchResp.Msg.GetApprovals()))
	}
	// Replaying the identical request returns the recorded batch without new approvals.
	replayedBatch, err := client.ApprovalService().CreateApprovalBatch(ctx, batchReq)
	if err != nil {
		t.Fatalf("CreateApprovalBatch replay: %v", err)
	}
	if replayedBatch.Msg.GetApprovalBatchId() != batchID ||
		len(replayedBatch.Msg.GetApprovals()) != 2 ||
		replayedBatch.Msg.GetApprovals()[0].GetId() != batchResp.Msg.GetApprovals()[0].GetId() ||
		replayedBatch.Msg.GetApprovals()[1].GetId() != batchResp.Msg.GetApprovals()[1].GetId() {
		t.Fatalf("create replay diverged: first=%s replay=%s", batchID, replayedBatch.Msg.GetApprovalBatchId())
	}

	pending, err := client.ListPendingApprovals(ctx, ws)
	if err != nil {
		t.Fatalf("ListPendingApprovals: %v", err)
	}
	var ids []string
	for _, a := range pending {
		if a.ApprovalBatchID == batchID {
			ids = append(ids, a.ID)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("pending approvals for batch = %d, want 2", len(ids))
	}

	resolved, err := client.ResolveApproval(ctx, ws, ids[0], "approved", "", "", "desktop-e2e-resolve-approved")
	if err != nil {
		t.Fatalf("ResolveApproval(approved): %v", err)
	}
	if !resolved.WonCAS {
		t.Fatal("ResolveApproval(approved) did not win CAS")
	}
	// The desktop always sends a key, so a retried decision must replay, not fail.
	replayedResolve, err := client.ResolveApproval(ctx, ws, ids[0], "approved", "", "", "desktop-e2e-resolve-approved")
	if err != nil {
		t.Fatalf("ResolveApproval(approved) replay: %v", err)
	}
	if !replayedResolve.WonCAS || replayedResolve.Approval.Status != resolved.Approval.Status ||
		!replayedResolve.Approval.DecidedAt.Equal(resolved.Approval.DecidedAt) {
		t.Fatalf("resolved replay diverged: first=%+v replay=%+v", resolved, replayedResolve)
	}
	modified, err := client.ResolveApproval(ctx, ws, ids[1], "modified", `{"command":"echo modified"}`, "", "desktop-e2e-resolve-modified")
	if err != nil {
		t.Fatalf("ResolveApproval(modified): %v", err)
	}
	if modified.Approval.Status != "APPROVAL_STATUS_MODIFIED_APPROVED" {
		t.Fatalf("modified status = %s", modified.Approval.Status)
	}
	// The Hub wakes the session stream once the last approval resolves.
	if ev := recv(t, resumedStatuses, "approval wake status"); ev.Reason != "approval_batch_resolved" {
		t.Fatalf("wake status reason = %q, want approval_batch_resolved", ev.Reason)
	}

	// 6. Checkpoint create + restore through the client helper.
	cpResp, err := client.CheckpointService().CreateCheckpoint(ctx, desktopAuth(client, ws, &hubv1.CreateCheckpointRequest{
		WorkspaceId: ws,
		SessionId:   started.SessionID,
		MessageId:   userMsgID,
		Label:       "desktop-e2e",
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	checkpointID := cpResp.Msg.GetCheckpoint().GetId()
	list, err := client.ListCheckpoints(ctx, ws, started.SessionID, "", false, 20, "")
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	found := false
	for _, cp := range list.Checkpoints {
		if cp.ID == checkpointID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ListCheckpoints did not include %s", checkpointID)
	}
	restore, err := client.RestoreCheckpoint(ctx, ws, started.SessionID, checkpointID, 0, false, "")
	if err != nil {
		t.Fatalf("RestoreCheckpoint: %v", err)
	}
	if restore.NewHeadMessageID != userMsgID {
		t.Fatalf("restored head = %s, want %s", restore.NewHeadMessageID, userMsgID)
	}
	if ev := recv(t, resumedStatuses, "checkpoint status"); ev.Reason != "checkpoint_restored" {
		t.Fatalf("status reason = %q, want checkpoint_restored", ev.Reason)
	}

	// 7. Board stream resume: snapshot, drop the connection, finish the session,
	// then replay the session_completed delta from the last cursor.
	boardCtx, boardCancel := context.WithCancel(ctx)
	boardSnapshots := make(chan BoardSnapshot, 4)
	boardCursors := make(chan string, 8)
	go func() {
		_ = client.StreamBoard(boardCtx, ws, "", StreamConfig{MaxAttempts: 1}, BoardHandlers{
			OnSnapshot: func(s BoardSnapshot) { send(boardSnapshots, s) },
			OnCursor:   func(id string) { send(boardCursors, id) },
		})
	}()
	if snap := recv(t, boardSnapshots, "board snapshot"); snap.WorkspaceID != ws {
		t.Fatalf("board snapshot workspace = %s, want %s", snap.WorkspaceID, ws)
	}
	boardCursor := recv(t, boardCursors, "board cursor")
	boardCancel()

	// Finish the session and confirm the terminal status reaches the client.
	if _, err := control.HubControlService().SessionFinish(ctx, desktopAuth(control, ws, &hubv1.SessionFinishRequest{
		SessionId:      started.SessionID,
		TerminalStatus: hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED,
		TerminalReason: "desktop e2e complete",
	})); err != nil {
		t.Fatalf("SessionFinish: %v", err)
	}
	if ev := recv(t, resumedStatuses, "terminal status"); ev.NewStatus != "SESSION_STATUS_COMPLETED" {
		t.Fatalf("terminal status = %s, want SESSION_STATUS_COMPLETED", ev.NewStatus)
	}
	resumedCancel()

	boardResumeCtx, boardResumeCancel := context.WithCancel(ctx)
	defer boardResumeCancel()
	boardEvents := make(chan BoardEvent, 8)
	resumedBoardSnapshots := make(chan BoardSnapshot, 4)
	go func() {
		_ = client.StreamBoard(boardResumeCtx, ws, boardCursor, StreamConfig{MaxAttempts: 1}, BoardHandlers{
			OnSnapshot: func(s BoardSnapshot) { send(resumedBoardSnapshots, s) },
			OnEvent:    func(e BoardEvent) { send(boardEvents, e) },
		})
	}()
	recv(t, boardEvents, "resumed board delta")
	select {
	case s := <-resumedBoardSnapshots:
		t.Fatalf("resumed board stream sent a snapshot (%s) instead of replaying", s.WorkspaceID)
	default:
	}
	boardResumeCancel()

	// The board now reflects the released task.
	finalBoard, err := client.FetchBoard(ctx, ws)
	if err != nil {
		t.Fatalf("FetchBoard after finish: %v", err)
	}
	var liveTask *BoardTask
	for i := range finalBoard.Tasks {
		if finalBoard.Tasks[i].ID == task.ID {
			liveTask = &finalBoard.Tasks[i]
			break
		}
	}
	if liveTask == nil {
		t.Fatalf("task %s missing from board", task.ID)
	}
	if liveTask.ActiveSessionID != "" {
		t.Fatalf("task active_session_id = %q after finish, want empty", liveTask.ActiveSessionID)
	}
}

func pushDesktopBlocks(t *testing.T, ctx context.Context, c *Client, ws, sessionID, idem string, blocks []*hubv1.MessageBlockInput) *hubv1.PushMessageBlocksResponse {
	t.Helper()
	resp, err := c.HubControlService().PushMessageBlocks(ctx, desktopAuth(c, ws, &hubv1.PushMessageBlocksRequest{
		SessionId:      sessionID,
		IdempotencyKey: idem,
		Blocks:         blocks,
	}))
	if err != nil {
		t.Fatalf("PushMessageBlocks(%s): %v", idem, err)
	}
	return resp.Msg
}

// desktopAuth builds an authenticated request. The node control RPCs have no
// workspace_id in their bodies, so the workspace header is mandatory.
func desktopAuth[T any](c *Client, ws string, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	c.withAuth(req)
	if ws != "" {
		req.Header().Set("X-Workspace-Id", ws)
	}
	return req
}

func persistedBlockIDs(t *testing.T, resp *hubv1.PushMessageBlocksResponse) []string {
	t.Helper()
	blocks := resp.GetPersistedBlocks()
	if len(blocks) != 2 {
		t.Fatalf("persisted blocks = %d, want 2", len(blocks))
	}
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.GetBlockId() == "" {
			t.Fatal("persisted block has empty id")
		}
		out = append(out, b.GetBlockId())
	}
	return out
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(e2eWait):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

func recvSessionEvent(t *testing.T, ch <-chan SessionEvent, match func(SessionEvent) bool) SessionEvent {
	t.Helper()
	deadline := time.Now().Add(e2eWait)
	for {
		select {
		case ev := <-ch:
			if match(ev) {
				return ev
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("timed out waiting for session event")
		}
	}
}

func send[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

func hasWorkspace(workspaces []Workspace, want string) bool {
	for _, ws := range workspaces {
		if ws.ID == want {
			return true
		}
	}
	return false
}
