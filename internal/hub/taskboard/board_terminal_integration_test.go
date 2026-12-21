package taskboard

import (
	"context"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
)

func insertActiveSessionTx(t *testing.T, h *queueDispatchHarness, taskID *uuid.UUID, parentID *uuid.UUID, maxBudget, spent, reserved string) uuid.UUID {
	t.Helper()
	sessionID := connectx.NewUUIDv7()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := db.WithSystemTx(ctx, h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, device_id, task_id, parent_session_id,
				title, max_budget_usd, spent_usd, reserved_budget_usd, status,
				created_by_user_id, session_depth, call_chain,
				execution_started_at, execution_deadline_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				'terminal-test', $7::numeric, $8::numeric, $9::numeric, 'active',
				$10, 0, '{}', clock_timestamp(), clock_timestamp() + interval '1 hour'
			)`,
			sessionID, h.f.wsID, h.f.agentID, h.f.onlineDev, taskID, parentID,
			maxBudget, spent, reserved, h.f.userID,
		); err != nil {
			return err
		}
		if taskID != nil {
			_, err := tx.Exec(ctx, `UPDATE tasks SET active_session_id = $2 WHERE id = $1`, *taskID, sessionID)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert active session: %v", err)
	}
	return sessionID
}

func taskColumnCategory(t *testing.T, h *queueDispatchHarness, taskID uuid.UUID) string {
	t.Helper()
	return taskGraphScalar[string](t, h.sysPool, `
		SELECT c.category FROM tasks t JOIN task_columns c ON c.id = t.column_id WHERE t.id = $1`, taskID)
}

func TestFinishTaskSessionCompletedPromotesToReview(t *testing.T) {
	h := newQueueDispatchHarness(t)
	taskID := taskGraphAddTask(t, h.sysPool, h.f, "complete me", "active", nil, &h.f.onlineDev)
	sessionID := insertActiveSessionTx(t, h, &taskID, nil, "3", "0", "0")

	res, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, sessionID, "completed", "done", nil, nil)
	if err != nil {
		t.Fatalf("FinishTaskSession: %v", err)
	}
	if !res.Transitioned || res.AutoMovedToCol == nil {
		t.Fatalf("res = %+v, want transitioned with auto move", res)
	}
	if got := taskColumnCategory(t, h, taskID); got != "review" {
		t.Fatalf("task column category = %q, want review", got)
	}

	// Terminal replay is idempotent even with a stale fencing token.
	stale := int64(999)
	replay, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, sessionID, "completed", "done", &h.f.onlineDev, &stale)
	if err != nil {
		t.Fatalf("terminal replay: %v", err)
	}
	if replay.Transitioned || !replay.AlreadyTerminal || replay.Status != "completed" {
		t.Fatalf("terminal replay = %+v, want already_terminal completed", replay)
	}
}

func TestFinishTaskSessionFailedRollsBackWithRetryCooldown(t *testing.T) {
	h := newQueueDispatchHarness(t)
	taskID := taskGraphAddTask(t, h.sysPool, h.f, "fail once", "active", nil, &h.f.onlineDev)
	sessionID := insertActiveSessionTx(t, h, &taskID, nil, "3", "0", "0")

	res, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, sessionID, "failed", "boom", nil, nil)
	if err != nil {
		t.Fatalf("FinishTaskSession: %v", err)
	}
	if !res.RolledBack || res.AutoRetryCount != 1 {
		t.Fatalf("res = %+v, want rollback with auto_retry_count=1", res)
	}
	if got := taskColumnCategory(t, h, taskID); got != "ready" {
		t.Fatalf("task column category = %q, want ready", got)
	}

	// A second failure inside the cooldown must not increment the retry counter.
	second := insertActiveSessionTx(t, h, &taskID, nil, "3", "0", "0")
	res2, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, second, "failed", "boom again", nil, nil)
	if err != nil {
		t.Fatalf("second FinishTaskSession: %v", err)
	}
	if res2.RolledBack || res2.AutoRetryCount != 1 {
		t.Fatalf("second res = %+v, want no rollback and auto_retry_count=1", res2)
	}
	if got := taskGraphScalar[int16](t, h.sysPool, `SELECT auto_retry_count FROM tasks WHERE id = $1`, taskID); got != 1 {
		t.Fatalf("auto_retry_count = %d, want 1", got)
	}
}

func TestConvergeTerminalSessionsAppliesRetryExactlyOnce(t *testing.T) {
	h := newQueueDispatchHarness(t)
	taskID := taskGraphAddTask(t, h.sysPool, h.f, "reaped", "active", nil, &h.f.onlineDev)
	sessionID := insertActiveSessionTx(t, h, &taskID, nil, "3", "0", "0")

	ctx := context.Background()
	if err := db.WithSystemTx(ctx, h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			SELECT transitioned FROM session_execution_finish($1::uuid, 'failed', 'execution_deadline_exceeded', NULL::uuid, NULL::bigint)`,
			sessionID)
		return err
	}); err != nil {
		t.Fatalf("sql converged finish: %v", err)
	}

	if n, err := h.board.ConvergeTerminalSessions(ctx, 50); err != nil || n != 1 {
		t.Fatalf("ConvergeTerminalSessions = %d, %v; want 1, nil", n, err)
	}
	if got := taskColumnCategory(t, h, taskID); got != "ready" {
		t.Fatalf("task column category = %q, want ready", got)
	}
	if got := taskGraphScalar[int16](t, h.sysPool, `SELECT auto_retry_count FROM tasks WHERE id = $1`, taskID); got != 1 {
		t.Fatalf("auto_retry_count = %d, want 1", got)
	}

	// A second convergence pass must not increment again.
	if n, err := h.board.ConvergeTerminalSessions(ctx, 50); err != nil || n != 0 {
		t.Fatalf("second ConvergeTerminalSessions = %d, %v; want 0, nil", n, err)
	}
	if got := taskGraphScalar[int16](t, h.sysPool, `SELECT auto_retry_count FROM tasks WHERE id = $1`, taskID); got != 1 {
		t.Fatalf("auto_retry_count after second pass = %d, want 1", got)
	}
}

func TestConvergeTerminalSessionsScansOlderThanOneHour(t *testing.T) {
	h := newQueueDispatchHarness(t)
	taskID := taskGraphAddTask(t, h.sysPool, h.f, "old reaped", "active", nil, &h.f.onlineDev)
	sessionID := insertActiveSessionTx(t, h, &taskID, nil, "3", "0", "0")
	parentID := insertActiveSessionTx(t, h, nil, nil, "10", "0", "2")
	childID := insertActiveSessionTx(t, h, nil, &parentID, "2", "0.5", "0")

	ctx := context.Background()
	if err := db.WithSystemTx(ctx, h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			SELECT transitioned FROM session_execution_finish($1::uuid, 'failed', 'execution_deadline_exceeded', NULL::uuid, NULL::bigint)`,
			sessionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			SELECT transitioned FROM session_execution_finish($1::uuid, 'completed', 'done', NULL::uuid, NULL::bigint)`,
			childID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE sessions SET terminal_at = clock_timestamp() - interval '2 hours'
			WHERE id = ANY($1::uuid[])`, []uuid.UUID{sessionID, childID})
		return err
	}); err != nil {
		t.Fatalf("sql converged finish + backdate: %v", err)
	}

	if n, err := h.board.ConvergeTerminalSessions(ctx, 50); err != nil || n != 2 {
		t.Fatalf("ConvergeTerminalSessions = %d, %v; want 2, nil", n, err)
	}
	if got := taskColumnCategory(t, h, taskID); got != "ready" {
		t.Fatalf("old terminal task column category = %q, want ready", got)
	}
	if got := taskGraphScalar[int16](t, h.sysPool, `SELECT auto_retry_count FROM tasks WHERE id = $1`, taskID); got != 1 {
		t.Fatalf("old terminal auto_retry_count = %d, want 1", got)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT reserved_budget_usd::text FROM sessions WHERE id = $1`, parentID); got != "0.000000" {
		t.Fatalf("old terminal parent reserved = %s, want 0.000000", got)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT spent_usd::text FROM sessions WHERE id = $1`, parentID); got != "0.500000" {
		t.Fatalf("old terminal parent spent = %s, want 0.500000", got)
	}

	if n, err := h.board.ConvergeTerminalSessions(ctx, 50); err != nil || n != 0 {
		t.Fatalf("second ConvergeTerminalSessions = %d, %v; want 0, nil", n, err)
	}
}

func TestFinishTaskSessionReleasesChildBudgetExactlyOnce(t *testing.T) {
	h := newQueueDispatchHarness(t)
	parentID := insertActiveSessionTx(t, h, nil, nil, "10", "0", "2")
	childID := insertActiveSessionTx(t, h, nil, &parentID, "2", "0.5", "0")

	if _, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, childID, "completed", "done", nil, nil); err != nil {
		t.Fatalf("finish child: %v", err)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT reserved_budget_usd::text FROM sessions WHERE id = $1`, parentID); got != "0.000000" {
		t.Fatalf("parent reserved = %s, want 0.000000 (full child reservation released)", got)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT spent_usd::text FROM sessions WHERE id = $1`, parentID); got != "0.500000" {
		t.Fatalf("parent spent = %s, want 0.500000 (child spend charged)", got)
	}

	// Replay must not release a second time.
	if _, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, childID, "completed", "done", nil, nil); err != nil {
		t.Fatalf("finish child replay: %v", err)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT reserved_budget_usd::text FROM sessions WHERE id = $1`, parentID); got != "0.000000" {
		t.Fatalf("parent reserved after replay = %s, want 0.000000", got)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT spent_usd::text FROM sessions WHERE id = $1`, parentID); got != "0.500000" {
		t.Fatalf("parent spent after replay = %s, want 0.500000", got)
	}
}

func TestStartTaskSessionPersistsRoutedWorkerNotCallerDevice(t *testing.T) {
	h := newQueueDispatchHarness(t)
	taskID := taskGraphAddTask(t, h.sysPool, h.f, "routed", "ready", nil, &h.f.onlineDev)

	webActor := BoardActor{
		ActorType: taskv1.ActorType_ACTOR_TYPE_USER,
		UserID:    &h.f.userID,
		DeviceID:  &h.f.roDev,
	}
	var resp *taskv1.StartTaskSessionResponse
	scope := db.Scope{UserID: &h.f.userID, WorkspaceID: &h.f.wsID}
	err := db.WithScopeTx(context.Background(), h.appPool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		resp, _, txErr = h.board.StartTaskSessionTx(ctx, tx, webActor, h.f.wsID, &taskv1.StartTaskSessionRequest{
			WorkspaceId: h.f.wsID.String(),
			TaskId:      taskID.String(),
		})
		return txErr
	})
	if err != nil {
		t.Fatalf("StartTaskSessionTx: %v", err)
	}
	sessionID, err := uuid.Parse(resp.GetSessionId())
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}
	got := taskGraphNullableUUID(t, h.sysPool, `SELECT device_id FROM sessions WHERE id = $1`, sessionID)
	if got == nil || *got != h.f.onlineDev {
		t.Fatalf("session device = %v, want routed worker %s (not caller %s)", got, h.f.onlineDev, h.f.roDev)
	}
}

func TestStartTaskSessionEnforcesWorkspaceConcurrency(t *testing.T) {
	h := newQueueDispatchHarness(t)
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET max_concurrent_sessions = 1 WHERE id = $1`, h.f.wsID)
		return err
	}); err != nil {
		t.Fatalf("set concurrency limit: %v", err)
	}

	taskA := taskGraphAddTask(t, h.sysPool, h.f, "concurrent A", "ready", nil, &h.f.onlineDev)
	taskB := taskGraphAddTask(t, h.sysPool, h.f, "concurrent B", "ready", nil, &h.f.onlineDev)

	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i, taskID := range []uuid.UUID{taskA, taskB} {
		wg.Add(1)
		go func(idx int, id uuid.UUID) {
			defer wg.Done()
			_, err := h.board.StartTaskSession(h.f.ctx(), connect.NewRequest(&taskv1.StartTaskSessionRequest{
				WorkspaceId:    h.f.wsID.String(),
				TaskId:         id.String(),
				IdempotencyKey: "concurrency-" + string(rune('a'+idx)),
			}))
			results <- err
		}(i, taskID)
	}
	wg.Wait()
	close(results)

	succeeded, limited := 0, 0
	for err := range results {
		switch {
		case err == nil:
			succeeded++
		case connect.CodeOf(err) == connect.CodeFailedPrecondition:
			limited++
		default:
			t.Fatalf("unexpected start error: %v", err)
		}
	}
	if succeeded != 1 || limited != 1 {
		t.Fatalf("concurrent starts succeeded=%d limited=%d, want 1/1", succeeded, limited)
	}
	if got := taskGraphScalar[int](t, h.sysPool, `
		SELECT count(*)::int FROM sessions WHERE workspace_id = $1 AND status IN ('active','waiting_approval','paused')`, h.f.wsID); got != 1 {
		t.Fatalf("active sessions = %d, want 1", got)
	}
}
