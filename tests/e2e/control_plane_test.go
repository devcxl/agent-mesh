package e2e

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
	"github.com/devcxl/agent-mesh/internal/testhub"
)

const (
	dialTimeout  = 10 * time.Second
	eventTimeout = 5 * time.Second
)

// TestControlPlaneLoop drives the real Hub through its public/internal
// ConnectRPC and SSE surfaces against PostgreSQL. Every assertion is made on
// client-visible state, so a regression in wiring, RLS scope propagation, or
// event fan-out fails the test.
func TestControlPlaneLoop(t *testing.T) {
	// Keep the global startup reconcile off: this test shares the CI database
	// with other packages, and a global convergence pass can reap their
	// fixtures and cause random flakes. Reconcile is covered by reaper tests.
	hub := testhub.New(t, testhub.Options{RunStartupReconcile: false})
	workspaceID := hub.Bootstrap.WorkspaceID.String()

	httpClient := &http.Client{Timeout: dialTimeout}
	public := hub.PublicURL
	internal := hub.InternalURL

	// Login is the only unauthenticated call; build it without auth headers.
	authClient := authv1connect.NewAuthServiceClient(httpClient, public)
	loginCtx, loginCancel := context.WithTimeout(context.Background(), dialTimeout)
	defer loginCancel()
	loginResp, err := authClient.LoginLocal(loginCtx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             hub.OwnerEmail,
		Password:          hub.OwnerPassword,
		DeviceFingerprint: "e2e-desktop-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	token := loginResp.Msg.GetAccessToken()
	if token == "" {
		t.Fatal("LoginLocal returned an empty access token")
	}

	headers := authHeaders{token: token, workspaceID: workspaceID}
	opts := []connect.ClientOption{connect.WithInterceptors(headers)}
	clients := e2eClients{
		auth:       authv1connect.NewAuthServiceClient(httpClient, public, opts...),
		board:      taskv1connect.NewTaskBoardServiceClient(httpClient, public, opts...),
		hub:        hubv1connect.NewHubControlServiceClient(httpClient, internal, opts...),
		publicHub:  hubv1connect.NewHubControlServiceClient(httpClient, public, opts...),
		approval:   hubv1connect.NewApprovalServiceClient(httpClient, public, opts...),
		checkpoint: hubv1connect.NewCheckpointServiceClient(httpClient, public, opts...),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// 1. Identity and workspace discovery.
	meResp, err := clients.auth.GetMe(ctx, connect.NewRequest(&authv1.GetMeRequest{}))
	if err != nil {
		t.Fatalf("GetMe: %v", err)
	}
	if got := meResp.Msg.GetUser().GetId(); got != hub.Bootstrap.UserID.String() {
		t.Fatalf("GetMe user = %s, want %s", got, hub.Bootstrap.UserID)
	}
	wsResp, err := clients.auth.ListWorkspaces(ctx, connect.NewRequest(&authv1.ListWorkspacesRequest{PageSize: 50}))
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	if !containsWorkspace(wsResp.Msg.GetWorkspaces(), workspaceID) {
		t.Fatalf("ListWorkspaces did not include bootstrap workspace %s", workspaceID)
	}

	// 2. Board snapshot + create + move, observed over the board event stream.
	boardResp, err := clients.board.GetBoard(ctx, connect.NewRequest(&taskv1.GetBoardRequest{WorkspaceId: workspaceID}))
	if err != nil {
		t.Fatalf("GetBoard: %v", err)
	}
	columns := boardResp.Msg.GetColumns()
	if len(columns) < 2 {
		t.Fatalf("default board has %d columns, want >= 2", len(columns))
	}
	sourceCol, targetCol := columns[0].GetId(), columns[1].GetId()

	boardEvents := openStream(ctx, func(ctx context.Context) (*connect.ServerStreamForClient[taskv1.SubscribeBoardEventsResponse], error) {
		return clients.board.SubscribeBoardEvents(ctx, connect.NewRequest(&taskv1.SubscribeBoardEventsRequest{WorkspaceId: workspaceID}))
	})
	defer boardEvents.close()
	boardSnap := boardEvents.next(t)
	if boardSnap.GetSnapshot() == nil {
		t.Fatalf("board stream first event = %T, want snapshot", boardSnap.GetPayload())
	}

	taskResp, err := clients.board.CreateTask(ctx, connect.NewRequest(&taskv1.CreateTaskRequest{
		WorkspaceId:    workspaceID,
		ColumnId:       sourceCol,
		Title:          "E2E control-plane task",
		Description:    "created by tests/e2e",
		IdempotencyKey: "e2e-create-task",
	}))
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Msg.GetTask().GetId()
	if taskID == "" {
		t.Fatal("CreateTask returned empty task id")
	}

	moveResp, err := clients.board.MoveTask(ctx, connect.NewRequest(&taskv1.MoveTaskRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TargetColumnId: targetCol,
		IdempotencyKey: "e2e-move-task",
	}))
	if err != nil {
		t.Fatalf("MoveTask: %v", err)
	}
	if got := moveResp.Msg.GetTask().GetColumnId(); got != targetCol {
		t.Fatalf("MoveTask column = %s, want %s", got, targetCol)
	}
	waitForBoardEvent(t, boardEvents, func(ev *taskv1.SubscribeBoardEventsResponse) bool {
		if moved := ev.GetTaskMoved(); moved != nil {
			return moved.GetTaskId() == taskID && moved.GetToColumnId() == targetCol
		}
		if upserted := ev.GetTaskUpserted(); upserted != nil {
			return upserted.GetTask().GetId() == taskID && upserted.GetTask().GetColumnId() == targetCol
		}
		return false
	})

	// 3. Start a task session on the seeded agent. StartTaskSession now routes
	// through the dependency/dispatch gate (as cmd/agent-hub does), so give the
	// workspace one online execute device; without it the Hub correctly queues
	// the session instead of claiming execution.
	seedOnlineExecuteDevice(t, ctx, hub)
	startResp, err := clients.board.StartTaskSession(ctx, connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		AgentId:        hub.AgentID.String(),
		MaxBudgetUsd:   "5.000000",
		IdempotencyKey: "e2e-start-session",
	}))
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	sessionID := startResp.Msg.GetSessionId()
	if sessionID == "" {
		t.Fatal("StartTaskSession returned empty session id")
	}
	if startResp.Msg.GetQueued() {
		t.Fatalf("StartTaskSession unexpectedly queued: %s", startResp.Msg.GetQueueReason())
	}

	// 4. Session stream: snapshot, live delta, then reconnect replay.
	sessionEvents := openStream(ctx, func(ctx context.Context) (*connect.ServerStreamForClient[hubv1.SubscribeSessionStreamResponse], error) {
		return clients.publicHub.SubscribeSessionStream(ctx, connect.NewRequest(&hubv1.SubscribeSessionStreamRequest{SessionId: sessionID}))
	})

	snap := sessionEvents.next(t)
	if snap.GetSnapshot() == nil {
		t.Fatalf("session stream first event = %T, want snapshot", snap.GetPayload())
	}
	if got := snap.GetSnapshot().GetSessionId(); got != sessionID {
		t.Fatalf("snapshot session id = %s, want %s", got, sessionID)
	}
	if got := snap.GetSnapshot().GetStatus(); got != hubv1.SessionStatus_SESSION_STATUS_ACTIVE {
		t.Fatalf("snapshot status = %v, want ACTIVE", got)
	}

	userMsgID := uuid.NewString()
	pushUser := pushBlocks(t, ctx, clients.hub, sessionID, "e2e-push-user", []*hubv1.MessageBlockInput{{
		MessageId:     userMsgID,
		SeqIndex:      0,
		BlockType:     hubv1.BlockType_BLOCK_TYPE_TEXT,
		Content:       "please run the command",
		IsFinal:       true,
		MessageRole:   hubv1.MessageRole_MESSAGE_ROLE_USER,
		MessageStatus: hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
	}})
	if pushUser.GetAcceptedCount() != 1 {
		t.Fatalf("PushMessageBlocks accepted %d, want 1", pushUser.GetAcceptedCount())
	}

	_, userEventID := waitForDelta(t, sessionEvents, userMsgID)
	if userEventID == "" {
		t.Fatal("delta event is missing its Last-Event-ID cursor")
	}

	// Simulate a dropped connection: close the stream, mutate while offline, then
	// resume strictly from the last observed cursor.
	sessionEvents.close()
	assistantTextID := uuid.NewString()
	pushBlocks(t, ctx, clients.hub, sessionID, "e2e-push-assistant-text", []*hubv1.MessageBlockInput{{
		MessageId:       assistantTextID,
		SeqIndex:        0,
		BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
		Content:         "working on it",
		IsFinal:         true,
		MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		ParentMessageId: userMsgID,
	}})

	resumed := openStream(ctx, func(ctx context.Context) (*connect.ServerStreamForClient[hubv1.SubscribeSessionStreamResponse], error) {
		return clients.publicHub.SubscribeSessionStream(ctx, connect.NewRequest(&hubv1.SubscribeSessionStreamRequest{
			SessionId:   sessionID,
			LastEventId: userEventID,
		}))
	})
	defer resumed.close()
	replay := resumed.next(t)
	if replay.GetSnapshot() != nil {
		t.Fatal("resumed stream replayed a snapshot instead of buffered deltas")
	}
	if got := replay.GetBlockDelta().GetMessageId(); got != assistantTextID {
		t.Fatalf("replayed delta message = %s, want %s", got, assistantTextID)
	}

	// 5. Assistant tool-use message with two blocks, persisted for approvals.
	toolMsgID := uuid.NewString()
	toolPush := pushBlocks(t, ctx, clients.hub, sessionID, "e2e-push-tool-use", []*hubv1.MessageBlockInput{
		{
			MessageId:       toolMsgID,
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TOOL_USE,
			Content:         "echo hi",
			PayloadJson:     `{"tool_name":"bash","arguments":{"command":"echo hi"}}`,
			ToolCallId:      "e2e-call-1",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
			ParentMessageId: assistantTextID,
		},
		{
			MessageId:       toolMsgID,
			SeqIndex:        1,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TOOL_USE,
			Content:         "rm -rf build",
			PayloadJson:     `{"tool_name":"bash","arguments":{"command":"rm -rf build"}}`,
			ToolCallId:      "e2e-call-2",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
			ParentMessageId: assistantTextID,
		},
	})
	persisted := toolPush.GetPersistedBlocks()
	if len(persisted) != 2 {
		t.Fatalf("persisted blocks = %d, want 2", len(persisted))
	}
	blockIDs := []string{persisted[0].GetBlockId(), persisted[1].GetBlockId()}
	for _, id := range blockIDs {
		if id == "" {
			t.Fatal("persisted tool-use block has empty id")
		}
	}
	waitForDelta(t, resumed, toolMsgID)

	messages, err := clients.hub.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId: sessionID,
		Limit:     20,
	}))
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages.Msg.GetMessages()) != 3 {
		t.Fatalf("ListMessages returned %d messages, want 3", len(messages.Msg.GetMessages()))
	}

	// Concurrent duplicate block pushes must execute exactly once: the loser
	// waits for the winner's claim and replays its recorded response.
	concurrentMsgID := uuid.NewString()
	concurrentPushReq := &hubv1.PushMessageBlocksRequest{
		SessionId:      sessionID,
		IdempotencyKey: "e2e-push-concurrent",
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       concurrentMsgID,
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:         "concurrent duplicate attempt",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
			ParentMessageId: assistantTextID,
		}},
	}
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
			resp, err := clients.hub.PushMessageBlocks(ctx, connect.NewRequest(concurrentPushReq))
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
		if got := out.resp.Msg.GetAcceptedCount(); got != 1 {
			t.Fatalf("concurrent accepted blocks = %d, want 1", got)
		}
		blocks := out.resp.Msg.GetPersistedBlocks()
		if len(blocks) != 1 {
			t.Fatalf("concurrent persisted blocks = %d, want 1", len(blocks))
		}
		if concurrentBlockID == "" {
			concurrentBlockID = blocks[0].GetBlockId()
		} else if blocks[0].GetBlockId() != concurrentBlockID {
			t.Fatalf("concurrent persisted block id diverged: %s != %s", blocks[0].GetBlockId(), concurrentBlockID)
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

	// 6. Approval batch: create, list, resolve approved + modified with idempotency keys.
	createReq := &hubv1.CreateApprovalBatchRequest{
		WorkspaceId:    workspaceID,
		SessionId:      sessionID,
		TtlSeconds:     300,
		IdempotencyKey: "e2e-create-approval-batch",
		Items: []*hubv1.ApprovalItemInput{
			{
				MessageBlockId:        blockIDs[0],
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"echo hi"}`,
				RiskReason:            "runs a shell command",
			},
			{
				MessageBlockId:        blockIDs[1],
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"rm -rf build"}`,
				RiskReason:            "destructive shell command",
			},
		},
	}
	batchResp, err := clients.approval.CreateApprovalBatch(ctx, connect.NewRequest(createReq))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	batchID := batchResp.Msg.GetApprovalBatchId()
	if batchID == "" || len(batchResp.Msg.GetApprovals()) != 2 {
		t.Fatalf("CreateApprovalBatch batch=%q approvals=%d", batchID, len(batchResp.Msg.GetApprovals()))
	}
	// Replaying the identical create request returns the same batch without new rows.
	replayedBatch, err := clients.approval.CreateApprovalBatch(ctx, connect.NewRequest(createReq))
	if err != nil {
		t.Fatalf("CreateApprovalBatch replay: %v", err)
	}
	if replayedBatch.Msg.GetApprovalBatchId() != batchID ||
		len(replayedBatch.Msg.GetApprovals()) != 2 ||
		replayedBatch.Msg.GetApprovals()[0].GetId() != batchResp.Msg.GetApprovals()[0].GetId() ||
		replayedBatch.Msg.GetApprovals()[1].GetId() != batchResp.Msg.GetApprovals()[1].GetId() {
		t.Fatalf("create replay diverged: first=%s replay=%s", batchID, replayedBatch.Msg.GetApprovalBatchId())
	}
	approvalIDs := []string{}

	pending, err := clients.approval.ListPendingApprovals(ctx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
		WorkspaceId: &workspaceID,
		PageSize:    50,
	}))
	if err != nil {
		t.Fatalf("ListPendingApprovals: %v", err)
	}
	for _, a := range pending.Msg.GetApprovals() {
		if a.GetApprovalBatchId() == batchID {
			approvalIDs = append(approvalIDs, a.GetId())
		}
	}
	if len(approvalIDs) != 2 {
		t.Fatalf("ListPendingApprovals returned %d approvals for batch, want 2", len(approvalIDs))
	}

	modifiedArgs := `{"command":"echo modified"}`
	approveReq := &hubv1.ResolveApprovalRequest{
		WorkspaceId:    workspaceID,
		ApprovalId:     approvalIDs[0],
		Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		DecisionNote:   "looks safe",
		IdempotencyKey: "e2e-resolve-approved",
	}
	approvedResp, err := clients.approval.ResolveApproval(ctx, connect.NewRequest(approveReq))
	if err != nil {
		t.Fatalf("ResolveApproval(approved): %v", err)
	}
	if got := approvedResp.Msg.GetApproval().GetStatus(); got != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("approved status = %v, want APPROVED", got)
	}
	if !approvedResp.Msg.GetWonCas() || approvedResp.Msg.GetRemainingPendingInBatch() != 1 {
		t.Fatalf("approved response = %+v, want won CAS with 1 remaining", approvedResp.Msg)
	}
	// Replaying the same key + request returns the recorded decision, not a new CAS.
	approvedReplay, err := clients.approval.ResolveApproval(ctx, connect.NewRequest(approveReq))
	if err != nil {
		t.Fatalf("ResolveApproval(approved) replay: %v", err)
	}
	if !approvedReplay.Msg.GetWonCas() ||
		approvedReplay.Msg.GetApproval().GetStatus() != approvedResp.Msg.GetApproval().GetStatus() ||
		approvedReplay.Msg.GetRemainingPendingInBatch() != approvedResp.Msg.GetRemainingPendingInBatch() ||
		!approvedReplay.Msg.GetApproval().GetDecidedAt().AsTime().Equal(approvedResp.Msg.GetApproval().GetDecidedAt().AsTime()) {
		t.Fatalf("approved replay diverged: first=%+v replay=%+v", approvedResp.Msg, approvedReplay.Msg)
	}

	// Concurrent duplicate submissions for the same approval must decide once.
	modifiedReq := &hubv1.ResolveApprovalRequest{
		WorkspaceId:           workspaceID,
		ApprovalId:            approvalIDs[1],
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: modifiedArgs,
		DecisionNote:          "scope reduced",
		IdempotencyKey:        "e2e-resolve-modified",
	}
	type resolveOutcome struct {
		resp *connect.Response[hubv1.ResolveApprovalResponse]
		err  error
	}
	modResults := make(chan resolveOutcome, 2)
	var modWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		modWG.Add(1)
		go func() {
			defer modWG.Done()
			resp, err := clients.approval.ResolveApproval(ctx, connect.NewRequest(modifiedReq))
			modResults <- resolveOutcome{resp: resp, err: err}
		}()
	}
	modWG.Wait()
	close(modResults)

	var modifiedResp *hubv1.ResolveApprovalResponse
	for out := range modResults {
		if out.err != nil {
			t.Fatalf("ResolveApproval(modified) concurrent: %v", out.err)
		}
		msg := out.resp.Msg
		if got := msg.GetApproval().GetStatus(); got != hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED {
			t.Fatalf("modified status = %v, want MODIFIED_APPROVED", got)
		}
		if msg.GetApproval().GetModifiedArgumentsJson() == "" {
			t.Fatal("modified approval did not persist modified arguments")
		}
		if msg.GetRemainingPendingInBatch() != 0 {
			t.Fatalf("remaining_pending_in_batch = %d, want 0", msg.GetRemainingPendingInBatch())
		}
		if modifiedResp == nil {
			modifiedResp = msg
			continue
		}
		if !msg.GetApproval().GetDecidedAt().AsTime().Equal(modifiedResp.GetApproval().GetDecidedAt().AsTime()) {
			t.Fatalf("concurrent same-key decisions diverged: %+v vs %+v", modifiedResp, msg)
		}
	}

	// Resolution publishes a status resume on the session stream.
	waitForStatus(t, resumed, "approval_batch_resolved")

	// 7. Checkpoint + restore (with a safety snapshot of the newer head).
	cpResp, err := clients.checkpoint.CreateCheckpoint(ctx, connect.NewRequest(&hubv1.CreateCheckpointRequest{
		WorkspaceId:    workspaceID,
		SessionId:      sessionID,
		MessageId:      userMsgID,
		Label:          "e2e-before-tool-use",
		GitHeadSha:     "0123456789abcdef0123456789abcdef01234567",
		GitTreeSha:     "89abcdef0123456789abcdef0123456789abcdef",
		AgentStateJson: `{"step":1}`,
		IdempotencyKey: "e2e-create-checkpoint",
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	checkpointID := cpResp.Msg.GetCheckpoint().GetId()
	if checkpointID == "" {
		t.Fatal("CreateCheckpoint returned empty id")
	}
	cpList, err := clients.checkpoint.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		WorkspaceId: workspaceID,
		SessionId:   sessionID,
		PageSize:    20,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	if !containsCheckpoint(cpList.Msg.GetCheckpoints(), checkpointID) {
		t.Fatalf("ListCheckpoints did not include %s", checkpointID)
	}

	restoreResp, err := clients.checkpoint.RestoreCheckpoint(ctx, connect.NewRequest(&hubv1.RestoreCheckpointRequest{
		WorkspaceId:          workspaceID,
		SessionId:            sessionID,
		CheckpointId:         checkpointID,
		CreateSafetySnapshot: true,
		IdempotencyKey:       "e2e-restore-checkpoint",
	}))
	if err != nil {
		t.Fatalf("RestoreCheckpoint: %v", err)
	}
	if got := restoreResp.Msg.GetNewHeadMessageId(); got != userMsgID {
		t.Fatalf("restore head = %s, want %s", got, userMsgID)
	}
	waitForStatus(t, resumed, "checkpoint_restored")

	// 8. Finish the session and assert converged task/session state.
	finishResp, err := clients.hub.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:      sessionID,
		TerminalStatus: hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED,
		TerminalReason: "e2e complete",
		IdempotencyKey: "e2e-finish-session",
	}))
	if err != nil {
		t.Fatalf("SessionFinish: %v", err)
	}
	if !finishResp.Msg.GetTransitioned() {
		t.Fatalf("SessionFinish did not transition (status=%s)", finishResp.Msg.GetStatus())
	}
	waitForStatus(t, resumed, "e2e complete")

	afterBoard, err := clients.board.ListTasks(ctx, connect.NewRequest(&taskv1.ListTasksRequest{WorkspaceId: workspaceID, PageSize: 200}))
	if err != nil {
		t.Fatalf("ListTasks after finish: %v", err)
	}
	var task *taskv1.Task
	for _, cand := range afterBoard.Msg.GetTasks() {
		if cand.GetId() == taskID {
			task = cand
			break
		}
	}
	if task == nil {
		t.Fatalf("task %s missing from board after finish", taskID)
	}
	if task.GetActiveSessionId() != "" {
		t.Fatalf("task active_session_id = %q after finish, want empty", task.GetActiveSessionId())
	}

	finalSnap := openStream(ctx, func(ctx context.Context) (*connect.ServerStreamForClient[hubv1.SubscribeSessionStreamResponse], error) {
		return clients.publicHub.SubscribeSessionStream(ctx, connect.NewRequest(&hubv1.SubscribeSessionStreamRequest{SessionId: sessionID}))
	})
	defer finalSnap.close()
	if got := finalSnap.next(t).GetSnapshot().GetStatus(); got != hubv1.SessionStatus_SESSION_STATUS_COMPLETED {
		t.Fatalf("final session status = %v, want COMPLETED", got)
	}
}

// seedOnlineExecuteDevice grants the bootstrap workspace an online execute
// device so StartTaskSession can route and claim execution. It mirrors the
// production dispatch gate introduced with the dependency DAG.
func seedOnlineExecuteDevice(t *testing.T, ctx context.Context, hub *testhub.Hub) uuid.UUID {
	t.Helper()

	deviceID := uuid.New()
	if _, err := hub.SysPool.Exec(ctx, `
		INSERT INTO devices (
			id, device_fingerprint, name, device_type, acl_role, status, owner_user_id
		) VALUES ($1, $2, 'E2E online worker', 'server_node', 'worker_node', 'online', $3)`,
		deviceID, "e2e-online-"+deviceID.String(), hub.Bootstrap.UserID,
	); err != nil {
		t.Fatalf("seed online device: %v", err)
	}
	if _, err := hub.SysPool.Exec(ctx, `
		INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
		VALUES ($1, $2, 'execute', $3)`,
		deviceID, hub.Bootstrap.WorkspaceID, hub.Bootstrap.UserID,
	); err != nil {
		t.Fatalf("grant online device: %v", err)
	}
	return deviceID
}
