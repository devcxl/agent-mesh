package taskboard

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func setColumnWIPLimit(t *testing.T, sysPool *pgxpool.Pool, columnID uuid.UUID, limit int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE task_columns SET wip_limit = $2 WHERE id = $1`, columnID, limit)
		return err
	}); err != nil {
		t.Fatalf("set wip limit: %v", err)
	}
}

func TestBoardMoveWIPSoftAndHardIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)

	target := f.cols["active"]
	setColumnWIPLimit(t, sysPool, target, 1)
	_ = taskGraphAddTask(t, sysPool, f, "already-active", "active", nil, nil)
	source := taskGraphAddTask(t, sysPool, f, "move-me", "backlog", nil, nil)

	pub := &taskGraphRecordingPublisher{}
	userSvc, err := NewBoardService(appPool, WithBoardEventPublisher(pub))
	if err != nil {
		t.Fatalf("new user board service: %v", err)
	}

	req := func(taskID uuid.UUID, override bool) *connect.Request[taskv1.MoveTaskRequest] {
		return connect.NewRequest(&taskv1.MoveTaskRequest{
			WorkspaceId:          f.wsID.String(),
			TaskId:               taskID.String(),
			TargetColumnId:       target.String(),
			WipOverrideConfirmed: override,
		})
	}

	// Hard WIP: a human actor without override is rejected.
	_, err = userSvc.MoveTask(f.ctx(), req(source, false))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("hard WIP error = %v (%v), want FailedPrecondition", err, connect.CodeOf(err))
	}
	if !errors.Is(err, ErrWIPLimitExceeded) {
		t.Fatalf("hard WIP cause = %v, want ErrWIPLimitExceeded", err)
	}
	if got := taskGraphScalar[uuid.UUID](t, sysPool, `SELECT column_id FROM tasks WHERE id = $1`, source); got != f.cols["backlog"] {
		t.Fatalf("failed move changed column to %s", got)
	}

	// Human with explicit override succeeds and records wip_override.
	if _, err := userSvc.MoveTask(f.ctx(), req(source, true)); err != nil {
		t.Fatalf("override move: %v", err)
	}
	if got := taskGraphScalar[uuid.UUID](t, sysPool, `SELECT column_id FROM tasks WHERE id = $1`, source); got != target {
		t.Fatalf("override move column = %s, want %s", got, target)
	}
	eventType, payload := taskGraphLatestEvent(t, sysPool, source)
	if eventType != "wip_override" {
		t.Fatalf("latest event = %q, want wip_override", eventType)
	}
	var userPayload map[string]any
	if err := json.Unmarshal(payload, &userPayload); err != nil {
		t.Fatalf("decode wip payload: %v", err)
	}
	if userPayload["soft_wip"] != false || userPayload["confirmed"] != true {
		t.Fatalf("unexpected human override payload %s", payload)
	}

	// Soft WIP: an agent actor may exceed the limit without an explicit override.
	agentTask := taskGraphAddTask(t, sysPool, f, "agent-move", "backlog", nil, nil)
	device := f.onlineDev
	workspace := f.wsID
	agentSvc, err := NewBoardService(appPool,
		WithBoardEventPublisher(pub),
		WithBoardScopeExtractor(func(context.Context) (db.Scope, bool) {
			return db.Scope{DeviceID: &device, WorkspaceID: &workspace}, true
		}),
		WithBoardPrincipalExtractor(func(context.Context) (auth.Principal, bool) {
			return auth.Principal{DeviceID: &device, WorkspaceID: &workspace, IsDevice: true}, true
		}),
	)
	if err != nil {
		t.Fatalf("new agent board service: %v", err)
	}
	if _, err := agentSvc.MoveTask(context.Background(), req(agentTask, false)); err != nil {
		t.Fatalf("soft WIP move: %v", err)
	}
	eventType, payload = taskGraphLatestEvent(t, sysPool, agentTask)
	if eventType != "wip_override" {
		t.Fatalf("agent latest event = %q, want wip_override", eventType)
	}
	var agentPayload map[string]any
	if err := json.Unmarshal(payload, &agentPayload); err != nil {
		t.Fatalf("decode agent wip payload: %v", err)
	}
	if agentPayload["soft_wip"] != true || agentPayload["confirmed"] != false {
		t.Fatalf("unexpected agent override payload %s", payload)
	}
	if got := taskGraphScalar[uuid.UUID](t, sysPool, `SELECT column_id FROM tasks WHERE id = $1`, agentTask); got != target {
		t.Fatalf("agent move column = %s, want %s", got, target)
	}
}
