package gateway

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestAcquireWorktreeLeaseHonoursWorkspaceCapacity proves the waiting_input +
// pending_turn -> active promotion cannot bypass max_concurrent_sessions.
func TestAcquireWorktreeLeaseHonoursWorkspaceCapacity(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	// The fixture already has one active and one waiting_approval session.
	if _, err := sysPool.Exec(ctx,
		`UPDATE workspaces SET max_concurrent_sessions = 1 WHERE id = $1`, f.workspace); err != nil {
		t.Fatalf("set workspace limit: %v", err)
	}

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, nil)

	appended, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.acquireSession.String(), "capacity-append-"+uuid.NewString(),
		appendTextBlock("do another turn"),
	))
	if err != nil {
		t.Fatalf("append for acquire session: %v", err)
	}
	if appended.Msg.GetMessageId() == "" {
		t.Fatal("append returned no message id")
	}

	acquired, err := client.AcquireWorktreeLease(ctx, connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:              f.freeWTID.String(),
		SessionId:               f.acquireSession.String(),
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "capacity-acquire-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("AcquireWorktreeLease over capacity: %v", err)
	}
	if acquired.Msg.GetAcquired() || acquired.Msg.GetReason() != "workspace_concurrency_reached" {
		t.Fatalf("acquire over capacity = %+v, want workspace_concurrency_reached", acquired.Msg)
	}

	var status string
	if err := sysPool.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, f.acquireSession).Scan(&status); err != nil {
		t.Fatalf("read session status: %v", err)
	}
	if status != "waiting_input" {
		t.Fatalf("session status = %s, want waiting_input (promotion must be refused)", status)
	}
}

// TestTurnEndAndReacquireIntegration proves the follow-mode node contract: an
// appended turn is promoted by lease acquire, TurnEnd releases the epoch and
// parks the session, a replay is a no-op, and the next append can be acquired
// again with a fresh epoch.
func TestTurnEndAndReacquireIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, nil)

	// 1. A waiting_input session without a pending turn cannot be acquired.
	blocked, err := client.AcquireWorktreeLease(ctx, connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:              f.freeWTID.String(),
		SessionId:               f.waitingSession.String(),
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "acquire-idle-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("AcquireWorktreeLease(idle): %v", err)
	}
	if blocked.Msg.GetAcquired() || blocked.Msg.GetReason() != "awaiting_input" {
		t.Fatalf("idle acquire = %+v, want awaiting_input", blocked.Msg)
	}

	// 2. Append a follow-up to the session that has a pending turn, then acquire.
	appended, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.acquireSession.String(), "turn-append-"+uuid.NewString(),
		appendTextBlock("do another turn"),
	))
	if err != nil {
		t.Fatalf("append for acquire session: %v", err)
	}
	if appended.Msg.GetMessageId() == "" {
		t.Fatal("append returned no message id")
	}

	acquired, err := client.AcquireWorktreeLease(ctx, connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:              f.freeWTID.String(),
		SessionId:               f.acquireSession.String(),
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "acquire-turn-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("AcquireWorktreeLease(pending): %v", err)
	}
	if !acquired.Msg.GetAcquired() || acquired.Msg.GetFencingToken() != 1 {
		t.Fatalf("pending acquire = %+v, want epoch 1", acquired.Msg)
	}
	token := acquired.Msg.GetFencingToken()

	var (
		status   string
		pending  *time.Time
		epoch    *int64
		head     *uuid.UUID
		deviceID *uuid.UUID
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT status, pending_turn_at, execution_fencing_token, head_message_id, device_id
		FROM sessions WHERE id = $1`, f.acquireSession,
	).Scan(&status, &pending, &epoch, &head, &deviceID); err != nil {
		t.Fatalf("read promoted session: %v", err)
	}
	if status != "active" || pending != nil || epoch == nil || *epoch != token {
		t.Fatalf("promoted session = status %s pending %v epoch %v, want active/NULL/%d", status, pending, epoch, token)
	}

	// 3. Wrong epoch cannot end the turn.
	_, err = client.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token + 1,
		IdempotencyKey:       "turn-end-wrong-" + uuid.NewString(),
	}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("wrong epoch code = %v, want failed_precondition", got)
	}

	// 4. A stale turn_message_id cannot end a newer turn.
	_, err = client.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token,
		TurnMessageId:        f.headMessage.String(),
		IdempotencyKey:       "turn-end-stale-head-" + uuid.NewString(),
	}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("stale turn message code = %v, want failed_precondition", got)
	}

	// 5. TurnEnd parks the session and releases the lease/epoch.
	endKey := "turn-end-" + uuid.NewString()
	endResp, err := client.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token,
		TurnMessageId:        head.String(),
		IdempotencyKey:       endKey,
	}))
	if err != nil {
		t.Fatalf("SessionTurnEnd: %v", err)
	}
	if !endResp.Msg.GetTransitioned() || !endResp.Msg.GetLeaseReleased() ||
		endResp.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("turn end = %+v", endResp.Msg)
	}
	var (
		leaseSession *uuid.UUID
		worktreeTok  int64
		deadline     *time.Time
		started      *time.Time
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT status, execution_fencing_token, execution_deadline_at, execution_started_at, pending_turn_at
		FROM sessions WHERE id = $1`, f.acquireSession,
	).Scan(&status, &epoch, &deadline, &started, &pending); err != nil {
		t.Fatalf("read parked session: %v", err)
	}
	if status != "waiting_input" || epoch != nil || deadline != nil || started != nil || pending != nil {
		t.Fatalf("parked session = %s epoch %v deadline %v started %v pending %v",
			status, epoch, deadline, started, pending)
	}
	if err := sysPool.QueryRow(ctx, `
		SELECT lease_session_id, fencing_token FROM worktrees WHERE id = $1`, f.freeWTID,
	).Scan(&leaseSession, &worktreeTok); err != nil {
		t.Fatalf("read worktree: %v", err)
	}
	if leaseSession != nil {
		t.Fatalf("lease still held by %s", *leaseSession)
	}
	if worktreeTok != token {
		t.Fatalf("worktree fencing token = %d, want retained %d", worktreeTok, token)
	}

	// 6. Replay is cached; a new key on an idle session is a no-op.
	replay, err := client.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token,
		TurnMessageId:        head.String(),
		IdempotencyKey:       endKey,
	}))
	if err != nil {
		t.Fatalf("replayed turn end: %v", err)
	}
	if !replay.Msg.GetTransitioned() || replay.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("replayed turn end = %+v", replay.Msg)
	}
	noop, err := client.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token,
		IdempotencyKey:       "turn-end-noop-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("no-op turn end: %v", err)
	}
	if noop.Msg.GetTransitioned() || noop.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("no-op turn end = %+v, want transitioned=false waiting_input", noop.Msg)
	}

	// 7. A new append can be acquired with the next epoch.
	if _, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.acquireSession.String(), "turn-append-2-"+uuid.NewString(),
		appendTextBlock("third turn"),
	)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	second, err := client.AcquireWorktreeLease(ctx, connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:              f.freeWTID.String(),
		SessionId:               f.acquireSession.String(),
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "acquire-turn-2-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if !second.Msg.GetAcquired() || second.Msg.GetFencingToken() != token+1 {
		t.Fatalf("second acquire = %+v, want epoch %d", second.Msg, token+1)
	}

	// 8. Actor checks: a user-only caller and a foreign device cannot end turns.
	writerScope := db.Scope{UserID: &f.userID, WorkspaceID: &f.workspace}
	writerClient, _ := startMultiTurnServer(t, appPool, writerScope, nil)
	_, err = writerClient.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token + 1,
		IdempotencyKey:       "turn-end-user-" + uuid.NewString(),
	}))
	if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
		t.Fatalf("user-only turn end code = %v, want permission_denied", got)
	}
	foreignScope := db.Scope{UserID: &f.userID, DeviceID: &f.device2ID, WorkspaceID: &f.workspace}
	foreignClient, _ := startMultiTurnServer(t, appPool, foreignScope, nil)
	_, err = foreignClient.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            f.acquireSession.String(),
		ExpectedFencingToken: token + 1,
		IdempotencyKey:       "turn-end-foreign-" + uuid.NewString(),
	}))
	if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
		t.Fatalf("foreign device turn end code = %v, want permission_denied", got)
	}
}

// TestWaitForTurnIntegration covers the node long-poll: idle timeout, ready
// after an append, cursor suppression, and closed after CloseSession.
func TestWaitForTurnIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, nil)

	// Idle session: no pending turn, so the long-poll returns after ~1s.
	start := time.Now()
	idle, err := client.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      f.waitingSession.String(),
		TimeoutSeconds: 1,
	}))
	if err != nil {
		t.Fatalf("WaitForTurn(idle): %v", err)
	}
	if idle.Msg.GetReady() || idle.Msg.GetClosed() {
		t.Fatalf("idle wait = %+v, want neither ready nor closed", idle.Msg)
	}
	if elapsed := time.Since(start); elapsed < 800*time.Millisecond {
		t.Fatalf("idle wait returned too early: %s", elapsed)
	}

	// A follow-up wakes the poll.
	appended, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.acquireSession.String(), "wait-append-"+uuid.NewString(),
		appendTextBlock("new turn"),
	))
	if err != nil {
		t.Fatalf("append for wait test: %v", err)
	}
	ready, err := client.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      f.acquireSession.String(),
		TimeoutSeconds: 3,
	}))
	if err != nil {
		t.Fatalf("WaitForTurn(ready): %v", err)
	}
	if !ready.Msg.GetReady() || ready.Msg.GetClosed() {
		t.Fatalf("ready wait = %+v", ready.Msg)
	}
	if ready.Msg.GetHeadMessageId() != appended.Msg.GetMessageId() {
		t.Fatalf("ready head = %s, want %s", ready.Msg.GetHeadMessageId(), appended.Msg.GetMessageId())
	}
	if ready.Msg.GetPendingTurnAt() == nil {
		t.Fatal("ready wait has no pending_turn_at")
	}

	// The same head is not news again.
	again, err := client.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      f.acquireSession.String(),
		AfterMessageId: appended.Msg.GetMessageId(),
		TimeoutSeconds: 1,
	}))
	if err != nil {
		t.Fatalf("WaitForTurn(after): %v", err)
	}
	if again.Msg.GetReady() {
		t.Fatalf("cursor wait = %+v, want not ready", again.Msg)
	}

	// Closing the session wakes a waiting node with closed=true.
	closedID := f.newWaitingSession(t, sysPool, "waiting_input")
	done := make(chan *connect.Response[hubv1.WaitForTurnResponse], 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := client.WaitForTurn(context.Background(), connect.NewRequest(&hubv1.WaitForTurnRequest{
			SessionId:      closedID.String(),
			TimeoutSeconds: 5,
		}))
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      closedID.String(),
		Abort:          true,
		IdempotencyKey: "close-wait-" + uuid.NewString(),
		Reason:         "test closed",
	})); err != nil {
		t.Fatalf("CloseSession for wait: %v", err)
	}
	select {
	case err := <-errCh:
		t.Fatalf("wait after close: %v", err)
	case res := <-done:
		if !res.Msg.GetClosed() {
			t.Fatalf("wait after close = %+v, want closed", res.Msg)
		}
		if res.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_ABORTED {
			t.Fatalf("closed status = %s, want aborted", res.Msg.GetStatus())
		}
	case <-time.After(6 * time.Second):
		t.Fatal("WaitForTurn did not observe the close")
	}

	// A foreign device cannot poll another device's session.
	foreignScope := db.Scope{UserID: &f.userID, DeviceID: &f.device2ID, WorkspaceID: &f.workspace}
	foreignClient, _ := startMultiTurnServer(t, appPool, foreignScope, nil)
	_, err = foreignClient.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      f.waitingSession.String(),
		TimeoutSeconds: 1,
	}))
	if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
		t.Fatalf("foreign wait code = %v, want permission_denied", got)
	}

	// The workspace writer (debug) path works without a device actor.
	writerScope := db.Scope{UserID: &f.userID, WorkspaceID: &f.workspace}
	writerClient, _ := startMultiTurnServer(t, appPool, writerScope, nil)
	if _, err := writerClient.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      f.waitingSession.String(),
		TimeoutSeconds: 1,
	})); err != nil {
		t.Fatalf("writer WaitForTurn: %v", err)
	}
}
