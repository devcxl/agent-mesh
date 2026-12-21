package taskboard

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devcxl/agent-mesh/internal/db"
)

func TestDepsAddRemoveCycleAndOrderIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	pub := &taskGraphRecordingPublisher{}
	svc, err := NewTaskGraphService(appPool, WithTaskGraphEventPublisher(pub))
	if err != nil {
		t.Fatal(err)
	}
	taskA := taskGraphAddTask(t, sysPool, f, "A", "ready", nil, nil)
	taskB := taskGraphAddTask(t, sysPool, f, "B", "ready", nil, nil)
	taskC := taskGraphAddTask(t, sysPool, f, "C", "ready", nil, nil)

	change, err := svc.AddDependencies(f.ctx(), f.wsID, taskB, []uuid.UUID{taskC, taskA, taskC}, f.actor())
	if err != nil {
		t.Fatalf("AddDependencies: %v", err)
	}
	if len(change.Added) != 2 || len(change.Skipped) != 0 || len(change.Edges) != 2 {
		t.Fatalf("unexpected change: %+v", change)
	}
	if change.Added[0].String() > change.Added[1].String() {
		t.Fatalf("added ids not sorted: %v", change.Added)
	}
	deps, err := svc.ListDependencies(f.ctx(), f.wsID, taskB)
	if err != nil || len(deps) != 2 {
		t.Fatalf("list deps: %v %+v", err, deps)
	}
	again, err := svc.AddDependencies(f.ctx(), f.wsID, taskB, []uuid.UUID{taskA, taskC}, f.actor())
	if err != nil {
		t.Fatalf("idempotent add: %v", err)
	}
	if len(again.Added) != 0 || len(again.Skipped) != 2 {
		t.Fatalf("duplicate add not idempotent: %+v", again)
	}
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, taskB, []uuid.UUID{taskB}, f.actor()); !errors.Is(err, ErrDependencySelf) {
		t.Fatalf("self edge: %v", err)
	}
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, taskA, []uuid.UUID{taskB}, f.actor()); !errors.Is(err, ErrDependencyCycle) {
		t.Fatalf("cycle edge: got %v, want ErrDependencyCycle", err)
	}
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, taskB, []uuid.UUID{uuid.New()}, f.actor()); !errors.Is(err, ErrDependencyNotFound) {
		t.Fatalf("missing target: %v", err)
	}
	if _, err := svc.RemoveDependency(f.ctx(), f.wsID, taskB, taskA, f.actor()); err != nil {
		t.Fatalf("remove: %v", err)
	}
	deps, _ = svc.ListDependencies(f.ctx(), f.wsID, taskB)
	if len(deps) != 1 || deps[0].TaskID != taskC {
		t.Fatalf("after remove: %+v", deps)
	}
	if pub.count() == 0 {
		t.Fatal("expected board events")
	}
}

func TestDepsDecomposeDepthAndHierarchyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	svc, err := NewTaskGraphService(appPool)
	if err != nil {
		t.Fatal(err)
	}
	root := taskGraphAddTask(t, sysPool, f, "root", "backlog", nil, nil)
	out, err := svc.DecomposeTask(f.ctx(), f.wsID, root, []SubtaskSpec{
		{Title: "child-a"},
		{Title: "child-b", DependsOn: []int{0}},
		{Title: "child-c", DependsOn: []int{0, 1}},
	}, f.actor())
	if err != nil {
		t.Fatalf("DecomposeTask: %v", err)
	}
	if len(out.Created) != 3 {
		t.Fatalf("created %d", len(out.Created))
	}
	for _, child := range out.Created {
		board := taskGraphScalar[uuid.UUID](t, sysPool, `SELECT board_id FROM tasks WHERE id = $1`, child.TaskID)
		parent := taskGraphNullableUUID(t, sysPool, `SELECT parent_task_id FROM tasks WHERE id = $1`, child.TaskID)
		if board != f.boardID || parent == nil || *parent != root {
			t.Fatalf("child %s board=%s parent=%v", child.TaskID, board, parent)
		}
	}
	direct, err := svc.ListDirectSubtasks(f.ctx(), f.wsID, root)
	if err != nil || len(direct) != 3 {
		t.Fatalf("direct subtasks: %v %d", err, len(direct))
	}
	parent, err := svc.GetParentTask(f.ctx(), f.wsID, out.Created[0].TaskID)
	if err != nil || parent == nil || parent.TaskID != root {
		t.Fatalf("parent lookup: %v %+v", err, parent)
	}
	tree, err := svc.ListTaskTree(f.ctx(), f.wsID, root)
	if err != nil || len(tree) != 4 || tree[0].TaskID != root || tree[0].Depth != 0 {
		t.Fatalf("tree: %v %+v", err, tree)
	}
	deps, err := svc.ListDependencies(f.ctx(), f.wsID, out.Created[2].TaskID)
	if err != nil || len(deps) != 2 {
		t.Fatalf("orchestration deps: %v %+v", err, deps)
	}
	if _, err := svc.DecomposeTask(f.ctx(), f.wsID, root, []SubtaskSpec{{Title: "x", DependsOn: []int{1}}}, f.actor()); !errors.Is(err, ErrSubtaskDependency) {
		t.Fatalf("forward dep accepted: %v", err)
	}
	otherCol := taskGraphScalar[uuid.UUID](t, sysPool, `SELECT id FROM task_columns WHERE board_id = $1 AND category = 'backlog'`, f.otherBoard)
	if _, err := svc.DecomposeTask(f.ctx(), f.wsID, root, []SubtaskSpec{{Title: "x", ColumnID: &otherCol}}, f.actor()); err == nil {
		t.Fatal("cross-board column accepted")
	}

	chain := taskGraphAddTask(t, sysPool, f, "depth-root", "backlog", nil, nil)
	current := chain
	for i := 0; i < MaxSubtaskDepth; i++ {
		res, err := svc.DecomposeTask(f.ctx(), f.wsID, current, []SubtaskSpec{{Title: "depth-step"}}, f.actor())
		if err != nil {
			t.Fatalf("depth step %d: %v", i, err)
		}
		current = res.Created[0].TaskID
	}
	if _, err := svc.DecomposeTask(f.ctx(), f.wsID, current, []SubtaskSpec{{Title: "too-deep"}}, f.actor()); !errors.Is(err, ErrSubtaskDepthExceeded) {
		t.Fatalf("depth cap not enforced: %v", err)
	}
}

func TestDepsStartGateOverrideAndReviewIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	pub := &taskGraphRecordingPublisher{}
	svc, err := NewTaskGraphService(appPool, WithTaskGraphEventPublisher(pub))
	if err != nil {
		t.Fatal(err)
	}
	prereq := taskGraphAddTask(t, sysPool, f, "prereq", "ready", nil, nil)
	target := taskGraphAddTask(t, sysPool, f, "target", "ready", nil, &f.onlineDev)
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, target, []uuid.UUID{prereq}, f.actor()); err != nil {
		t.Fatal(err)
	}
	elig, err := svc.CheckStartEligibility(f.ctx(), f.wsID, target)
	if err != nil {
		t.Fatalf("eligibility: %v", err)
	}
	if elig.Allowed || !elig.OverrideRequired || len(elig.UnfinishedDependencies) != 1 || elig.OverrideToken == "" {
		t.Fatalf("unexpected eligibility: %+v", elig)
	}
	if _, err := svc.PrepareTaskStart(f.ctx(), f.wsID, StartRequest{TaskID: target}, f.actor()); !errors.Is(err, ErrStartBlocked) {
		t.Fatalf("start without override: %v", err)
	}
	if _, err := svc.RecordStartOverride(f.ctx(), f.wsID, target, "wrong", "", f.actor()); !errors.Is(err, ErrStartOverrideTokenMismatch) {
		t.Fatalf("wrong token: %v", err)
	}
	override, err := svc.RecordStartOverride(f.ctx(), f.wsID, target, elig.OverrideToken, "ship it", f.actor())
	if err != nil {
		t.Fatalf("record override: %v", err)
	}
	eventType, payload := taskGraphLatestEvent(t, sysPool, target)
	if eventType != TaskGraphEventTypeUpdated {
		t.Fatalf("override event_type = %s", eventType)
	}
	var overridePayload map[string]any
	if err := json.Unmarshal(payload, &overridePayload); err != nil || overridePayload["kind"] != TaskGraphEventKindStartOverride {
		t.Fatalf("override payload: %v %s", err, payload)
	}
	route, err := svc.PrepareTaskStart(f.ctx(), f.wsID, StartRequest{TaskID: target, Override: &override}, f.actor())
	if err != nil || route.Queued || route.DeviceID == nil || *route.DeviceID != f.onlineDev {
		t.Fatalf("override start route: %v %+v", err, route)
	}
	taskGraphMoveTask(t, sysPool, f, prereq, "done")
	elig, err = svc.CheckStartEligibility(f.ctx(), f.wsID, target)
	if err != nil || !elig.Allowed || elig.OverrideRequired {
		t.Fatalf("post-done eligibility: %v %+v", err, elig)
	}

	rejection, err := svc.RejectReview(f.ctx(), target, "fix the failing test", f.actor())
	if err != nil {
		t.Fatalf("RejectReview: %v", err)
	}
	if rejection.Prompt == "" || rejection.ReviewNote != "fix the failing test" || len(rejection.ContextJSON) == 0 {
		t.Fatalf("rejection payload: %+v", rejection)
	}
	var rc ReviewContext
	if err := json.Unmarshal(rejection.ContextJSON, &rc); err != nil || rc.ReviewNote != rejection.ReviewNote {
		t.Fatalf("context json: %v %+v", err, rc)
	}
	note := taskGraphNullableString(t, sysPool, `SELECT review_note FROM tasks WHERE id = $1`, target)
	if note == nil || *note != "fix the failing test" {
		t.Fatalf("review_note = %v", note)
	}
	eventType, _ = taskGraphLatestEvent(t, sysPool, target)
	if eventType != TaskGraphEventTypeReviewRejected {
		t.Fatalf("review event_type = %s", eventType)
	}
	if err := svc.ResubmitForReview(f.ctx(), target, f.actor()); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	note = taskGraphNullableString(t, sysPool, `SELECT review_note FROM tasks WHERE id = $1`, target)
	if note != nil {
		t.Fatalf("review_note not cleared: %v", *note)
	}
	if pub.count() == 0 {
		t.Fatal("expected board events")
	}
}

func TestDepsRejectReviewClearsActiveSessionIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	svc, err := NewTaskGraphService(appPool)
	if err != nil {
		t.Fatal(err)
	}
	taskID := taskGraphAddTask(t, sysPool, f, "review-active-session", "review", nil, nil)

	sessionID := uuid.New()
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, task_id, title, status)
			VALUES ($1, $2, $3, $4, 'rejected review session', 'active')`,
			sessionID, f.wsID, f.agentID, taskID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE tasks SET active_session_id = $2 WHERE id = $1`, taskID, sessionID)
		return err
	}); err != nil {
		t.Fatalf("attach active session: %v", err)
	}

	if _, err := svc.RejectReview(f.ctx(), taskID, "needs another pass", f.actor()); err != nil {
		t.Fatalf("RejectReview: %v", err)
	}

	active := taskGraphNullableUUID(t, sysPool, `SELECT active_session_id FROM tasks WHERE id = $1`, taskID)
	if active != nil {
		t.Fatalf("active_session_id = %s, want NULL after review rejection", *active)
	}
	note := taskGraphNullableString(t, sysPool, `SELECT review_note FROM tasks WHERE id = $1`, taskID)
	if note == nil || *note != "needs another pass" {
		t.Fatalf("review_note = %v, want the rejection note", note)
	}
}

func TestDepsRoutingQueueAndDispatchIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	svc, err := NewTaskGraphService(appPool)
	if err != nil {
		t.Fatal(err)
	}
	offlineTask := taskGraphAddTask(t, sysPool, f, "offline", "ready", nil, &f.offlineDev)
	route, err := svc.PrepareTaskStart(f.ctx(), f.wsID, StartRequest{TaskID: offlineTask}, f.actor())
	if err != nil || !route.Queued || route.SessionID == nil || route.DeviceID == nil || *route.DeviceID != f.offlineDev {
		t.Fatalf("offline route: %v %+v", err, route)
	}
	if status := taskGraphScalar[string](t, sysPool, `SELECT status FROM sessions WHERE id = $1`, *route.SessionID); status != "queued" {
		t.Fatalf("session status = %s", status)
	}
	report, err := svc.DispatchQueued(context.Background(), f.wsID, 10)
	if err != nil || len(report.Claimed) != 0 {
		t.Fatalf("dispatch while offline: %v %+v", err, report)
	}
	taskGraphSetDeviceStatus(t, sysPool, f.offlineDev, "online")
	claimed, err := svc.ClaimQueuedTask(context.Background(), f.wsID, *route.SessionID)
	if err != nil {
		t.Fatalf("ClaimQueuedTask: %v", err)
	}
	if claimed.Status != "active" || claimed.DeviceID == nil || *claimed.DeviceID != f.offlineDev {
		t.Fatalf("claim result: %+v", claimed)
	}
	active := taskGraphNullableUUID(t, sysPool, `SELECT active_session_id FROM tasks WHERE id = $1`, offlineTask)
	if active == nil || *active != *route.SessionID {
		t.Fatalf("task not claimed: %v", active)
	}
	if status := taskGraphScalar[string](t, sysPool, `SELECT status FROM sessions WHERE id = $1`, *route.SessionID); status != "active" {
		t.Fatalf("session status after claim = %s", status)
	}

	scheduled := taskGraphAddTask(t, sysPool, f, "scheduled", "ready", nil, &f.offlineDev)
	taskGraphSetDeviceStatus(t, sysPool, f.offlineDev, "offline")
	queuedRoute, err := svc.PrepareTaskStart(f.ctx(), f.wsID, StartRequest{TaskID: scheduled}, f.actor())
	if err != nil || !queuedRoute.Queued {
		t.Fatalf("second queue: %v %+v", err, queuedRoute)
	}
	taskGraphSetDeviceStatus(t, sysPool, f.offlineDev, "online")
	report, err = svc.DispatchQueued(context.Background(), f.wsID, 10)
	if err != nil || len(report.Claimed) != 1 || len(report.Failures) != 0 {
		t.Fatalf("dispatch after online: %v %+v", err, report)
	}

	wrongWS := taskGraphAddTask(t, sysPool, f, "wrong-ws", "ready", nil, &f.otherDev)
	if _, err := svc.PrepareTaskStart(f.ctx(), f.wsID, StartRequest{TaskID: wrongWS}, f.actor()); !errors.Is(err, ErrDeviceNotEligible) {
		t.Fatalf("wrong-workspace device accepted: %v", err)
	}
	onlineTask := taskGraphAddTask(t, sysPool, f, "online", "ready", nil, &f.onlineDev)
	onlineRoute, err := svc.PrepareTaskStart(f.ctx(), f.wsID, StartRequest{TaskID: onlineTask}, f.actor())
	if err != nil || onlineRoute.Queued || onlineRoute.DeviceID == nil || *onlineRoute.DeviceID != f.onlineDev || onlineRoute.SessionID != nil {
		t.Fatalf("online route: %v %+v", err, onlineRoute)
	}
}

func TestDepsRLSDeniesCrossWorkspace(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	otherCol := taskGraphScalar[uuid.UUID](t, sysPool, `SELECT id FROM task_columns WHERE board_id = $1 AND category = 'ready'`, f.otherBoard)
	otherTask, otherDep := uuid.New(), uuid.New()
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position)
			VALUES ($1, $3, $4, $5, 'other-task', 'P2', 1000), ($2, $3, $4, $5, 'other-dep', 'P2', 2000)`,
			otherTask, otherDep, f.otherBoard, f.otherWSID, otherCol)
		return err
	}); err != nil {
		t.Fatalf("seed other task: %v", err)
	}
	user, ws := f.userID, f.wsID
	scopeA := db.Scope{UserID: &user, WorkspaceID: &ws}
	err := db.WithScopeTx(context.Background(), appPool, scopeA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO task_dependencies (workspace_id, task_id, depends_on_task_id) VALUES ($1, $2, $3)`, f.otherWSID, otherTask, otherDep)
		return err
	})
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("RLS cross-workspace write: err=%v", err)
	}
	svc, err := NewTaskGraphService(appPool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddDependencies(f.ctx(), f.otherWSID, otherTask, nil, f.actor()); !errors.Is(err, ErrTaskGraphWorkspaceMismatch) {
		t.Fatalf("workspace mismatch: %v", err)
	}
}
