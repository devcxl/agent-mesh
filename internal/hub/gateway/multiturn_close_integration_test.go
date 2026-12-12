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

// TestCloseSessionIntegration covers terminal close, board/task side effects,
// idempotent replay, and the phase-1 stop-the-turn rejection rules.
func TestCloseSessionIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()
	board := mustNewBoard(t, appPool)

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, board)

	key := "close-" + uuid.NewString()
	closed, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      f.closeSession.String(),
		IdempotencyKey: key,
	}))
	if err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if !closed.Msg.GetTransitioned() || closed.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_COMPLETED {
		t.Fatalf("close = %+v, want completed", closed.Msg)
	}
	if !closed.Msg.GetTaskReleased() {
		t.Fatalf("close did not release the task: %+v", closed.Msg)
	}

	var (
		status      string
		terminalAt  *time.Time
		taskSession *uuid.UUID
		columnID    uuid.UUID
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT status, terminal_at FROM sessions WHERE id = $1`, f.closeSession,
	).Scan(&status, &terminalAt); err != nil {
		t.Fatalf("read closed session: %v", err)
	}
	if status != "completed" || terminalAt == nil {
		t.Fatalf("closed session = %s terminal_at %v", status, terminalAt)
	}
	if err := sysPool.QueryRow(ctx, `
		SELECT active_session_id, column_id FROM tasks WHERE id = $1`, f.taskID,
	).Scan(&taskSession, &columnID); err != nil {
		t.Fatalf("read task: %v", err)
	}
	if taskSession != nil {
		t.Fatalf("task active_session_id = %s, want NULL", *taskSession)
	}
	if columnID != f.doneCol {
		t.Fatalf("task column = %s, want completion column %s", columnID, f.doneCol)
	}
	var events int
	if err := sysPool.QueryRow(ctx, `
		SELECT count(*)::int FROM task_events WHERE task_id = $1 AND event_type = 'session_completed'`,
		f.taskID,
	).Scan(&events); err != nil {
		t.Fatalf("count task events: %v", err)
	}
	if events != 1 {
		t.Fatalf("session_completed events = %d, want 1", events)
	}

	// Replay returns the cached outcome; a new key reports already_terminal.
	replay, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      f.closeSession.String(),
		IdempotencyKey: key,
	}))
	if err != nil {
		t.Fatalf("replayed CloseSession: %v", err)
	}
	if !replay.Msg.GetTransitioned() || replay.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_COMPLETED {
		t.Fatalf("replay = %+v", replay.Msg)
	}
	second, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      f.closeSession.String(),
		IdempotencyKey: "close-second-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("second CloseSession: %v", err)
	}
	if second.Msg.GetTransitioned() || !second.Msg.GetAlreadyTerminal() {
		t.Fatalf("second close = %+v, want already_terminal", second.Msg)
	}

	// Active/approval sessions must stop their turn first.
	for name, session := range map[string]uuid.UUID{
		"active":           f.activeSession,
		"waiting_approval": f.approvalSession,
	} {
		_, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
			WorkspaceId:    f.workspace.String(),
			SessionId:      session.String(),
			Abort:          true,
			IdempotencyKey: "close-" + name + "-" + uuid.NewString(),
		}))
		if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
			t.Fatalf("%s close code = %v, want failed_precondition", name, got)
		}
	}

	// Queued sessions require an explicit abort.
	_, err = client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      f.queuedSession.String(),
		IdempotencyKey: "close-queued-" + uuid.NewString(),
	}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("queued complete code = %v, want failed_precondition", got)
	}
	aborted, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      f.queuedSession.String(),
		Abort:          true,
		IdempotencyKey: "close-queued-abort-" + uuid.NewString(),
		Reason:         "user cancelled",
	}))
	if err != nil {
		t.Fatalf("queued abort: %v", err)
	}
	if !aborted.Msg.GetTransitioned() || aborted.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_ABORTED {
		t.Fatalf("queued abort = %+v", aborted.Msg)
	}

	// An aborted idle session records the aborted terminal state.
	idle := f.newWaitingSession(t, sysPool, "waiting_input")
	abortID, err := client.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.workspace.String(),
		SessionId:      idle.String(),
		Abort:          true,
		IdempotencyKey: "close-idle-abort-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("idle abort: %v", err)
	}
	if abortID.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_ABORTED {
		t.Fatalf("idle abort status = %s", abortID.Msg.GetStatus())
	}
	var leakPending *time.Time
	var idleStatus string
	if err := sysPool.QueryRow(ctx, `SELECT status, pending_turn_at FROM sessions WHERE id = $1`, idle).Scan(&idleStatus, &leakPending); err != nil {
		t.Fatalf("read idle close: %v", err)
	}
	if idleStatus != "aborted" || leakPending != nil {
		t.Fatalf("idle close = %s pending %v", idleStatus, leakPending)
	}

	// Cross-workspace close cannot see the session.
	otherScope := db.Scope{UserID: &f.otherUser, WorkspaceID: &f.otherWS}
	otherClient, _ := startMultiTurnServer(t, appPool, otherScope, board)
	_, err = otherClient.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.otherWS.String(),
		SessionId:      f.waitingSession.String(),
		IdempotencyKey: "close-cross-" + uuid.NewString(),
	}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Fatalf("cross-workspace close code = %v, want not_found", got)
	}
}

// TestReaperIgnoresWaitingInputIntegration proves convergence never finishes an
// idle session and only cleans an expired dangling lease.
func TestReaperIgnoresWaitingInputIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	idle := f.newWaitingSession(t, sysPool, "waiting_input")
	wtID := uuid.Must(uuid.NewV7())
	if _, err := sysPool.Exec(ctx, `
		INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha,
			lease_session_id, lease_device_id, lease_expires_at, fencing_token)
		VALUES ($1, $2, $3, 'mt-idle', '/tmp/mt-idle', 'agent/mt-idle', 'main', repeat('d', 40),
			$4, $3, clock_timestamp() - interval '5 minutes', 7)`,
		wtID, f.workspace, f.deviceID, idle,
	); err != nil {
		t.Fatalf("seed dangling idle lease: %v", err)
	}
	// An expired deadline on a waiting_input row must be ignored, not finished.
	if _, err := sysPool.Exec(ctx, `
		UPDATE sessions
		SET execution_started_at = clock_timestamp() - interval '2 hours',
		    execution_deadline_at = clock_timestamp() - interval '1 hour',
		    execution_fencing_token = NULL
		WHERE id = $1`, idle,
	); err != nil {
		t.Fatalf("age idle session: %v", err)
	}

	type actionRow struct {
		sessionID uuid.UUID
		action    string
		status    string
	}
	rows, err := sysPool.Query(ctx, `SELECT session_id, action, new_status FROM execution_lifecycle_converge(100, 30)`)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	var actions []actionRow
	for rows.Next() {
		var a actionRow
		if err := rows.Scan(&a.sessionID, &a.action, &a.status); err != nil {
			t.Fatalf("scan converge row: %v", err)
		}
		actions = append(actions, a)
	}
	rows.Close()

	for _, a := range actions {
		if a.sessionID == idle && a.action != "idle_lease_released" {
			t.Fatalf("reaper acted on idle session: %+v", a)
		}
	}
	var (
		status      string
		leaseHolder *uuid.UUID
	)
	if err := sysPool.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, idle).Scan(&status); err != nil {
		t.Fatalf("read idle session after converge: %v", err)
	}
	if status != "waiting_input" {
		t.Fatalf("idle session status = %s, want waiting_input", status)
	}
	if err := sysPool.QueryRow(ctx, `SELECT lease_session_id FROM worktrees WHERE id = $1`, wtID).Scan(&leaseHolder); err != nil {
		t.Fatalf("read idle worktree: %v", err)
	}
	if leaseHolder != nil {
		t.Fatalf("expired dangling lease still held by %s", *leaseHolder)
	}

	// Second pass is a no-op.
	var count int
	if err := sysPool.QueryRow(ctx, `SELECT count(*)::int FROM execution_lifecycle_converge(100, 30)`).Scan(&count); err != nil {
		t.Fatalf("second converge: %v", err)
	}
	if count != 0 {
		t.Fatalf("second converge acted on %d rows, want 0", count)
	}
	_ = appPool
}
