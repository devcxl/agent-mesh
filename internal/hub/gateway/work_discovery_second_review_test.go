package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func TestWaitForWorkReconcilesStaleApprovalEpochAfterInterveningLease(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	approvalSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	batchID, _ := seedDanglingApproval(t, sysPool, f, approvalSession)
	// Realistic starting epoch: session epoch and worktree epoch agree at 1.
	wdExec(t, sysPool, `UPDATE sessions SET execution_fencing_token = 1, device_id = $2 WHERE id = $1`, approvalSession, f.devExec)
	wdExec(t, sysPool, `UPDATE worktrees SET fencing_token = 1 WHERE id = $1`, f.wtExec)

	// Another session really acquires and releases the same worktree, advancing
	// the worktree fencing epoch past the stranded approval session's token.
	otherSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "active", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	otherWork, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_input", deviceID: &f.devExec, worktreeID: &f.wtSecond, pending: true,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))
	acq, err := client.AcquireWorktreeLease(ctx, connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId: f.wtExec.String(), SessionId: otherSession.String(),
		LeaseSeconds: 60, ExecutionTimeoutSeconds: 300,
		LeaseOwnerId: "stale-epoch-test", IdempotencyKey: "acquire-" + uuid.NewString(),
	}))
	if err != nil || !acq.Msg.GetAcquired() || acq.Msg.GetFencingToken() != 2 {
		t.Fatalf("intervening acquire = %+v err=%v, want token 2", acq, err)
	}
	rel, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		WorktreeId: f.wtExec.String(), SessionId: otherSession.String(),
		FencingToken: acq.Msg.GetFencingToken(), IdempotencyKey: "release-" + uuid.NewString(),
	}))
	if err != nil || !rel.Msg.GetReleased() {
		t.Fatalf("intervening release = %+v err=%v, want released", rel, err)
	}
	var worktreeFence int64
	if err := sysPool.QueryRow(ctx, `SELECT fencing_token FROM worktrees WHERE id=$1`, f.wtExec).Scan(&worktreeFence); err != nil {
		t.Fatal(err)
	}
	if worktreeFence != 2 {
		t.Fatalf("worktree fencing epoch = %d, want 2", worktreeFence)
	}

	// Discovery detects the permanently stale epoch, fails the stranded session
	// deterministically, cancels its approval and returns other work instead of
	// endlessly offering the unresumable approval.
	work := wdWait(t, client, 2, 16)
	if len(work) != 1 || work[0].GetSessionId() != otherWork.String() ||
		work[0].GetKind() != hubv1.WorkKind_WORK_KIND_PENDING_TURN {
		t.Fatalf("work after stale epoch = %+v, want only pending turn %s", work, otherWork)
	}
	var (
		status     string
		reason     *string
		apprStatus string
		waiters    int
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT status, terminal_reason FROM sessions WHERE id = $1`, approvalSession,
	).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || reason == nil || !strings.Contains(*reason, "approval_execution_epoch_stale") {
		t.Fatalf("stranded session state = status:%s reason:%v, want failed stale epoch", status, derefStrPtr(reason))
	}
	if err := sysPool.QueryRow(ctx, `SELECT status FROM tool_approvals WHERE approval_batch_id=$1`, batchID).Scan(&apprStatus); err != nil {
		t.Fatal(err)
	}
	if apprStatus != "cancelled" {
		t.Fatalf("stranded approval status = %q, want cancelled", apprStatus)
	}
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, approvalSession).Scan(&waiters); err != nil {
		t.Fatal(err)
	}
	if waiters != 0 {
		t.Fatalf("stranded waiter rows = %d, want 0", waiters)
	}
	// Excluding the other work session must now return nothing: the stale
	// approval never wins discovery again.
	resp, err := client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:    1,
		Limit:             16,
		ExcludeSessionIds: []string{otherWork.String()},
	}))
	if err != nil {
		t.Fatalf("WaitForWork after exclusion: %v", err)
	}
	if len(resp.Msg.GetWork()) != 0 {
		t.Fatalf("stale approval session still offered: %+v", resp.Msg.GetWork())
	}
}

func derefStrPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func TestWaitForWorkExcludeWorktreeIDs(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	first, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_input", deviceID: &f.devExec, worktreeID: &f.wtExec, pending: true,
	})
	second, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_input", deviceID: &f.devExec, worktreeID: &f.wtSecond, pending: true,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	resp, err := client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:     1,
		Limit:              16,
		ExcludeWorktreeIds: []string{f.wtExec.String()},
	}))
	if err != nil {
		t.Fatalf("WaitForWork exclude worktree: %v", err)
	}
	if len(resp.Msg.GetWork()) != 1 || resp.Msg.GetWork()[0].GetSessionId() != second.String() {
		t.Fatalf("exclude worktree work = %+v, want only session %s on second worktree (not %s)",
			resp.Msg.GetWork(), second, first)
	}
	if _, err := client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:     1,
		ExcludeWorktreeIds: []string{"not-a-uuid"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid exclude_worktree_ids error = %v, want InvalidArgument", err)
	}
}

func TestApprovalWaiterHeartbeatBindsDeviceBatchAndCleansUp(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	approvalSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	batchID, _ := seedDanglingApproval(t, sysPool, f, approvalSession)
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))
	wrongClient := startHubControlClient(t, appPool, wdScope(f, f.devSecond))

	// Wrong device cannot renew a waiter for a session assigned to another device.
	wrongResp, err := wrongClient.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: approvalSession.String(), ApprovalBatchId: batchID.String(),
	}))
	if err == nil {
		if wrongResp.Msg.GetAccepted() || wrongResp.Msg.GetReason() == "" {
			t.Fatalf("wrong-device waiter heartbeat accepted: %+v", wrongResp.Msg)
		}
	} else if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("wrong-device waiter heartbeat error = %v, want PermissionDenied or non-accepted", err)
	}

	// A heartbeat for a non-current batch is rejected and does not create a waiter row.
	otherBatch := uuid.New()
	resp, err := client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: approvalSession.String(), ApprovalBatchId: otherBatch.String(),
	}))
	if err != nil {
		t.Fatalf("stale batch heartbeat RPC: %v", err)
	}
	if resp.Msg.GetAccepted() || resp.Msg.GetReason() != "approval_batch_not_current" {
		t.Fatalf("stale batch heartbeat = %+v, want accepted=false approval_batch_not_current", resp.Msg)
	}
	var waiterCount int
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, approvalSession).Scan(&waiterCount); err != nil {
		t.Fatal(err)
	}
	if waiterCount != 0 {
		t.Fatalf("stale heartbeat created a waiter row (%d)", waiterCount)
	}

	// Valid heartbeat binds device and current batch.
	resp, err = client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: approvalSession.String(), ApprovalBatchId: batchID.String(),
	}))
	if err != nil || !resp.Msg.GetAccepted() {
		t.Fatalf("valid waiter heartbeat = %+v err=%v, want accepted", resp.Msg, err)
	}
	var (
		rowDevice string
		rowBatch  string
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT device_id::text, approval_batch_id::text FROM approval_waiters WHERE session_id=$1`, approvalSession,
	).Scan(&rowDevice, &rowBatch); err != nil {
		t.Fatal(err)
	}
	if rowDevice != f.devExec.String() || rowBatch != batchID.String() {
		t.Fatalf("waiter row device/batch = %s/%s, want %s/%s",
			rowDevice, rowBatch, f.devExec, batchID)
	}

	// A live stale waiter row from an old batch must not suppress the newer pause.
	wdExec(t, sysPool, `
		UPDATE approval_waiters SET approval_batch_id=$2, expires_at=clock_timestamp()+interval '1 minute'
		WHERE session_id=$1`, approvalSession, otherBatch)
	work := wdWait(t, client, 2, 16)
	if len(work) != 1 || work[0].GetKind() != hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME ||
		work[0].GetSessionId() != approvalSession.String() || work[0].GetApprovalBatchId() != batchID.String() {
		t.Fatalf("stale waiter row suppressed newer pause: %+v", work)
	}
	// Stale heartbeat for the old batch removes only the matching stale row and
	// must not overwrite/renew a newer batch's row.
	if _, err := client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: approvalSession.String(), ApprovalBatchId: batchID.String(),
	})); err != nil {
		t.Fatalf("restore valid waiter: %v", err)
	}
	// Send stale old-batch heartbeat; current row is B and must survive.
	resp, err = client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: approvalSession.String(), ApprovalBatchId: otherBatch.String(),
	}))
	if err != nil || resp.Msg.GetAccepted() {
		t.Fatalf("stale old-batch heartbeat = %+v err=%v, want non-accepted", resp.Msg, err)
	}
	if err := sysPool.QueryRow(ctx, `
		SELECT device_id::text, approval_batch_id::text FROM approval_waiters WHERE session_id=$1`, approvalSession,
	).Scan(&rowDevice, &rowBatch); err != nil {
		t.Fatal(err)
	}
	if rowBatch != batchID.String() {
		t.Fatalf("stale old-batch heartbeat overwrote current batch waiter row: batch=%s", rowBatch)
	}

	// Bounded expiry sweep removes expired rows, but a concurrently renewed
	// waiter row survives the sweep.
	expiredSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	renewedSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	for _, sid := range []uuid.UUID{expiredSession, renewedSession} {
		wdExec(t, sysPool, `
			INSERT INTO approval_waiters (session_id, workspace_id, device_id, approval_batch_id, expires_at)
			VALUES ($1, $2, $3, $4, clock_timestamp() - interval '5 seconds')`,
			sid, f.workspace, f.devExec, uuid.New())
	}
	tx, err := sysPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE approval_waiters SET expires_at = clock_timestamp() + interval '1 minute'
		WHERE session_id = $1`, renewedSession); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	hbDone := make(chan error, 1)
	go func() {
		_, hbErr := client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
			SessionId: approvalSession.String(), ApprovalBatchId: batchID.String(),
		}))
		hbDone <- hbErr
	}()
	time.Sleep(100 * time.Millisecond)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-hbDone:
		if err != nil {
			t.Fatalf("heartbeat with concurrent renewal: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("heartbeat blocked on concurrent waiter renewal")
	}
	var expiredLeft, renewedLeft int
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, expiredSession).Scan(&expiredLeft); err != nil {
		t.Fatal(err)
	}
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, renewedSession).Scan(&renewedLeft); err != nil {
		t.Fatal(err)
	}
	if expiredLeft != 0 {
		t.Fatalf("expired waiter row was not swept: %d", expiredLeft)
	}
	if renewedLeft != 1 {
		t.Fatalf("renewed waiter row was deleted by sweep: %d", renewedLeft)
	}
	// Cleanup row for atomic fixture state.
	wdExec(t, sysPool, `DELETE FROM approval_waiters WHERE session_id=$1`, renewedSession)

	// Terminal completion removes the waiter row immediately.
	token := int64(4)
	finish, err := client.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:            approvalSession.String(),
		TerminalStatus:       hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_FAILED,
		TerminalReason:       "test cleanup",
		ExpectedFencingToken: &token,
		IdempotencyKey:       "finish-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("SessionFinish: %v", err)
	}
	if !finish.Msg.GetTransitioned() && !finish.Msg.GetAlreadyTerminal() {
		t.Fatalf("SessionFinish response = %+v", finish.Msg)
	}
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, approvalSession).Scan(&waiterCount); err != nil {
		t.Fatal(err)
	}
	if waiterCount != 0 {
		t.Fatalf("waiter row survived session completion: %d", waiterCount)
	}
}
