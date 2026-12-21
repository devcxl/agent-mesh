package taskboard

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func newTaskGraphHarness(t *testing.T) (*TaskGraphHandler, *TaskGraphService, *pgxpool.Pool, taskGraphFixture) {
	t.Helper()
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	svc, err := NewTaskGraphService(appPool)
	if err != nil {
		t.Fatalf("NewTaskGraphService: %v", err)
	}
	return NewTaskGraphHandler(svc), svc, sysPool, f
}

func TestTaskGraphHandlerEdgesIdempotencyAndCycle(t *testing.T) {
	h, _, sysPool, f := newTaskGraphHarness(t)
	taskA := taskGraphAddTask(t, sysPool, f, "A", "ready", nil, nil)
	taskB := taskGraphAddTask(t, sysPool, f, "B", "ready", nil, nil)

	req := &taskv1.AddTaskDependenciesRequest{
		WorkspaceId:      f.wsID.String(),
		TaskId:           taskB.String(),
		DependsOnTaskIds: []string{taskA.String()},
		IdempotencyKey:   "add-a",
	}
	first, err := h.AddTaskDependencies(f.ctx(), connect.NewRequest(req))
	if err != nil {
		t.Fatalf("add dependencies: %v", err)
	}
	if len(first.Msg.GetAddedTaskIds()) != 1 {
		t.Fatalf("added = %v", first.Msg.GetAddedTaskIds())
	}
	replay, err := h.AddTaskDependencies(f.ctx(), connect.NewRequest(req))
	if err != nil || len(replay.Msg.GetAddedTaskIds()) != 1 {
		t.Fatalf("idempotent replay: %v %+v", err, replay)
	}
	conflict := &taskv1.AddTaskDependenciesRequest{
		WorkspaceId:    f.wsID.String(),
		TaskId:         taskB.String(),
		IdempotencyKey: "add-a",
	}
	if _, err := h.AddTaskDependencies(f.ctx(), connect.NewRequest(conflict)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("key conflict code = %v", connect.CodeOf(err))
	}
	if n := taskGraphScalar[int64](t, sysPool, `SELECT count(*) FROM task_dependencies WHERE task_id = $1`, taskB); n != 1 {
		t.Fatalf("replay duplicated edges: %d", n)
	}

	// B -> A exists; A -> B would close a cycle.
	if _, err := h.AddTaskDependencies(f.ctx(), connect.NewRequest(&taskv1.AddTaskDependenciesRequest{
		WorkspaceId:      f.wsID.String(),
		TaskId:           taskA.String(),
		DependsOnTaskIds: []string{taskB.String()},
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("cycle code = %v (%v)", connect.CodeOf(err), err)
	}

	graph, err := h.GetTaskGraph(f.ctx(), connect.NewRequest(&taskv1.GetTaskGraphRequest{
		WorkspaceId: f.wsID.String(), TaskId: taskB.String(),
	}))
	if err != nil {
		t.Fatalf("GetTaskGraph: %v", err)
	}
	if len(graph.Msg.GetGraph().GetDependencies()) != 1 || graph.Msg.GetGraph().GetStartAllowed() {
		t.Fatalf("graph = %+v", graph.Msg.GetGraph())
	}
	if graph.Msg.GetGraph().GetStartReason() != "dependencies_pending" || !graph.Msg.GetGraph().GetOverrideRequired() {
		t.Fatalf("gate snapshot = %+v", graph.Msg.GetGraph())
	}

	if _, err := h.RemoveTaskDependency(f.ctx(), connect.NewRequest(&taskv1.RemoveTaskDependencyRequest{
		WorkspaceId: f.wsID.String(), TaskId: taskB.String(), DependsOnTaskId: taskA.String(),
	})); err != nil {
		t.Fatalf("remove dependency: %v", err)
	}
}

func TestTaskGraphHandlerDecomposeAndReview(t *testing.T) {
	h, _, sysPool, f := newTaskGraphHarness(t)
	parent := taskGraphAddTask(t, sysPool, f, "parent", "backlog", nil, nil)

	if _, err := h.DecomposeTask(f.ctx(), connect.NewRequest(&taskv1.DecomposeTaskRequest{
		WorkspaceId: f.wsID.String(), TaskId: parent.String(),
		Subtasks: []*taskv1.SubtaskSpec{{Title: "bad", DependsOnIndexes: []int32{1}}},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("forward subtask dep code = %v", connect.CodeOf(err))
	}

	created, err := h.DecomposeTask(f.ctx(), connect.NewRequest(&taskv1.DecomposeTaskRequest{
		WorkspaceId: f.wsID.String(), TaskId: parent.String(),
		Subtasks: []*taskv1.SubtaskSpec{
			{Title: "child-a"},
			{Title: "child-b", DependsOnIndexes: []int32{0}},
		},
		IdempotencyKey: "decompose-1",
	}))
	if err != nil {
		t.Fatalf("DecomposeTask: %v", err)
	}
	if len(created.Msg.GetCreated()) != 2 || len(created.Msg.GetGraph().GetSubtasks()) != 2 {
		t.Fatalf("created=%d subtasks=%d", len(created.Msg.GetCreated()), len(created.Msg.GetGraph().GetSubtasks()))
	}
	replay, err := h.DecomposeTask(f.ctx(), connect.NewRequest(&taskv1.DecomposeTaskRequest{
		WorkspaceId: f.wsID.String(), TaskId: parent.String(),
		Subtasks: []*taskv1.SubtaskSpec{
			{Title: "child-a"},
			{Title: "child-b", DependsOnIndexes: []int32{0}},
		},
		IdempotencyKey: "decompose-1",
	}))
	if err != nil || len(replay.Msg.GetCreated()) != 2 {
		t.Fatalf("decompose replay: %v %+v", err, replay)
	}
	if n := taskGraphScalar[int64](t, sysPool, `SELECT count(*) FROM tasks WHERE parent_task_id = $1`, parent); n != 2 {
		t.Fatalf("decompose replay duplicated children: %d", n)
	}

	rejected, err := h.RejectReview(f.ctx(), connect.NewRequest(&taskv1.RejectReviewRequest{
		WorkspaceId: f.wsID.String(), TaskId: parent.String(), ReviewNote: "fix tests",
	}))
	if err != nil {
		t.Fatalf("RejectReview: %v", err)
	}
	if rejected.Msg.GetNextSessionPrompt() == "" || rejected.Msg.GetEventId() == "" || rejected.Msg.GetTask().GetReviewNote() != "fix tests" {
		t.Fatalf("reject response = %+v", rejected.Msg)
	}
	resubmitted, err := h.ResubmitReview(f.ctx(), connect.NewRequest(&taskv1.ResubmitReviewRequest{
		WorkspaceId: f.wsID.String(), TaskId: parent.String(),
	}))
	if err != nil || resubmitted.Msg.GetTask().GetReviewNote() != "" {
		t.Fatalf("resubmit: %v %+v", err, resubmitted.Msg)
	}
}

func TestBoardStartGatingUsesOverrideToken(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	svc, err := NewTaskGraphService(appPool)
	if err != nil {
		t.Fatal(err)
	}
	pub := &taskGraphRecordingPublisher{}
	board, err := NewBoardService(appPool,
		WithBoardEventPublisher(pub),
		WithBoardDependencyService(svc))
	if err != nil {
		t.Fatal(err)
	}
	prereq := taskGraphAddTask(t, sysPool, f, "prereq", "ready", nil, nil)
	target := taskGraphAddTask(t, sysPool, f, "target", "ready", nil, nil)
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, target, []uuid.UUID{prereq}, f.actor()); err != nil {
		t.Fatal(err)
	}

	start := func(req *taskv1.StartTaskSessionRequest) (*taskv1.StartTaskSessionResponse, error) {
		resp, err := board.StartTaskSession(f.ctx(), connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	base := &taskv1.StartTaskSessionRequest{WorkspaceId: f.wsID.String(), TaskId: target.String()}
	if _, err := start(base); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("blocked start code = %v (%v)", connect.CodeOf(err), err)
	}

	elig, err := svc.CheckStartEligibility(f.ctx(), f.wsID, target)
	if err != nil {
		t.Fatal(err)
	}
	// Adding another unfinished prerequisite invalidates the earlier token.
	other := taskGraphAddTask(t, sysPool, f, "other-prereq", "ready", nil, nil)
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, target, []uuid.UUID{other}, f.actor()); err != nil {
		t.Fatal(err)
	}
	stale := &taskv1.StartTaskSessionRequest{
		WorkspaceId:                 f.wsID.String(),
		TaskId:                      target.String(),
		DependencyOverrideConfirmed: true,
		DependencyOverrideToken:     elig.OverrideToken,
	}
	if _, err := start(stale); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale token code = %v (%v)", connect.CodeOf(err), err)
	}

	elig, err = svc.CheckStartEligibility(f.ctx(), f.wsID, target)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := &taskv1.StartTaskSessionRequest{
		WorkspaceId:                 f.wsID.String(),
		TaskId:                      target.String(),
		DependencyOverrideConfirmed: true,
		DependencyOverrideToken:     elig.OverrideToken,
		DependencyOverrideNote:      "ship ahead",
	}
	resp, err := start(confirmed)
	if err != nil {
		t.Fatalf("override start: %v", err)
	}
	if resp.GetSessionId() == "" {
		t.Fatal("missing session id")
	}
	if n := taskGraphScalar[int64](t, sysPool,
		`SELECT count(*) FROM task_events WHERE task_id = $1 AND payload->>'kind' = $2`,
		target, TaskGraphEventKindStartOverride); n != 1 {
		t.Fatalf("start override events = %d", n)
	}
	if pub.count() == 0 {
		t.Fatal("expected published events")
	}
}

func TestTaskGraphHandlerRLSCrossWorkspace(t *testing.T) {
	h, _, sysPool, f := newTaskGraphHarness(t)
	task := taskGraphAddTask(t, sysPool, f, "secret", "ready", nil, nil)
	if _, err := h.GetTaskGraph(f.ctx(), connect.NewRequest(&taskv1.GetTaskGraphRequest{
		WorkspaceId: f.otherWSID.String(), TaskId: task.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace graph code = %v (%v)", connect.CodeOf(err), err)
	}
}
