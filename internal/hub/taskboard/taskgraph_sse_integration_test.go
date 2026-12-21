package taskboard

import (
	"encoding/json"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type recordedDepsEvent struct {
	kind    string
	payload TaskGraphBoardEventPayload
	cursor  protocol.Cursor
}

func (p *taskGraphRecordingPublisher) take() []recordedDepsEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]recordedDepsEvent, 0, len(p.events))
	for _, ev := range p.events {
		var env struct {
			Type string                     `json:"type"`
			Data TaskGraphBoardEventPayload `json:"data"`
		}
		if err := json.Unmarshal(ev.Payload, &env); err != nil {
			continue
		}
		out = append(out, recordedDepsEvent{kind: env.Type, payload: env.Data, cursor: ev.ID})
	}
	p.events = nil
	return out
}

func filterDepsEvents(events []recordedDepsEvent, kind string) []recordedDepsEvent {
	out := make([]recordedDepsEvent, 0, len(events))
	for _, ev := range events {
		if ev.kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func TestDepsMutationsPublishTypedBoardEventsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	pub := &taskGraphRecordingPublisher{}
	svc, err := NewTaskGraphService(appPool, WithTaskGraphEventPublisher(pub))
	if err != nil {
		t.Fatal(err)
	}

	// --- add / remove -----------------------------------------------------
	taskA := taskGraphAddTask(t, sysPool, f, "A", "ready", nil, nil)
	taskB := taskGraphAddTask(t, sysPool, f, "B", "ready", nil, nil)
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, taskB, []uuid.UUID{taskA}, f.actor()); err != nil {
		t.Fatalf("add dependency: %v", err)
	}
	added := filterDepsEvents(pub.take(), TaskGraphBoardKindDependenciesChanged)
	if len(added) != 1 {
		t.Fatalf("added events = %d, want 1", len(added))
	}
	if added[0].payload.Change != TaskGraphBoardChangeAdded || added[0].payload.TaskID != taskB.String() {
		t.Fatalf("unexpected added payload: %+v", added[0].payload)
	}
	if len(added[0].payload.Added) != 1 || added[0].payload.Added[0].TaskID != taskA.String() ||
		added[0].payload.Added[0].Title != "A" {
		t.Fatalf("added endpoints = %+v", added[0].payload.Added)
	}
	if added[0].payload.EdgeCount != 1 || added[0].payload.GraphVersion == "" {
		t.Fatalf("edge metadata = %+v", added[0].payload)
	}
	if added[0].payload.WorkspaceID != f.wsID.String() {
		t.Fatalf("workspace = %q", added[0].payload.WorkspaceID)
	}
	if added[0].payload.Actor.UserID != f.userID.String() {
		t.Fatalf("actor = %+v", added[0].payload.Actor)
	}
	if added[0].cursor.Seq <= 0 || added[0].cursor.ID == "" {
		t.Fatalf("cursor = %+v", added[0].cursor)
	}
	if _, err := protocol.ParseCursor(added[0].cursor.Encode()); err != nil {
		t.Fatalf("cursor round-trip: %v", err)
	}

	// Duplicate insert is a no-op and must not re-publish.
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, taskB, []uuid.UUID{taskA}, f.actor()); err != nil {
		t.Fatalf("duplicate add: %v", err)
	}
	if dup := filterDepsEvents(pub.take(), TaskGraphBoardKindDependenciesChanged); len(dup) != 0 {
		t.Fatalf("duplicate add re-published %d events", len(dup))
	}

	if _, err := svc.RemoveDependency(f.ctx(), f.wsID, taskB, taskA, f.actor()); err != nil {
		t.Fatalf("remove dependency: %v", err)
	}
	removed := filterDepsEvents(pub.take(), TaskGraphBoardKindDependenciesChanged)
	if len(removed) != 1 {
		t.Fatalf("removed events = %d, want 1", len(removed))
	}
	if removed[0].payload.Change != TaskGraphBoardChangeRemoved || len(removed[0].payload.RemovedDependencyIDs) != 1 ||
		removed[0].payload.RemovedDependencyIDs[0] != taskA.String() || removed[0].payload.EdgeCount != 0 {
		t.Fatalf("unexpected removed payload: %+v", removed[0].payload)
	}
	if len(removed[0].payload.Removed) != 1 || removed[0].payload.Removed[0].Title != "A" {
		t.Fatalf("removed endpoints = %+v", removed[0].payload.Removed)
	}

	// --- decompose --------------------------------------------------------
	root := taskGraphAddTask(t, sysPool, f, "root", "backlog", nil, nil)
	out, err := svc.DecomposeTask(f.ctx(), f.wsID, root, []SubtaskSpec{
		{Title: "child-a"},
		{Title: "child-b", DependsOn: []int{0}},
	}, f.actor())
	if err != nil {
		t.Fatalf("decompose: %v", err)
	}
	decomposed := filterDepsEvents(pub.take(), TaskGraphBoardKindDecomposed)
	if len(decomposed) != 1 {
		t.Fatalf("decomposed events = %d, want 1", len(decomposed))
	}
	if decomposed[0].payload.TaskID != root.String() || decomposed[0].payload.SubtaskCount != len(out.Created) {
		t.Fatalf("decomposed payload = %+v", decomposed[0].payload)
	}
	if len(decomposed[0].payload.Subtasks) != len(out.Created) {
		t.Fatalf("subtask refs = %+v", decomposed[0].payload.Subtasks)
	}

	// --- review reject / resubmit ----------------------------------------
	if _, err := svc.RejectReview(f.ctx(), taskB, "needs tests", f.actor()); err != nil {
		t.Fatalf("reject review: %v", err)
	}
	rejected := filterDepsEvents(pub.take(), TaskGraphBoardKindReviewRejected)
	if len(rejected) != 1 {
		t.Fatalf("review_rejected events = %d, want 1", len(rejected))
	}
	if rejected[0].payload.TaskID != taskB.String() || rejected[0].payload.ReviewNote != "needs tests" {
		t.Fatalf("review_rejected payload = %+v", rejected[0].payload)
	}

	if err := svc.ResubmitForReview(f.ctx(), taskB, f.actor()); err != nil {
		t.Fatalf("resubmit review: %v", err)
	}
	resubmitted := filterDepsEvents(pub.take(), TaskGraphBoardKindReviewResubmitted)
	if len(resubmitted) != 1 {
		t.Fatalf("review_resubmitted events = %d, want 1", len(resubmitted))
	}
	if resubmitted[0].payload.TaskID != taskB.String() {
		t.Fatalf("review_resubmitted payload = %+v", resubmitted[0].payload)
	}

	// --- start override ---------------------------------------------------
	blocker := taskGraphAddTask(t, sysPool, f, "blocker", "ready", nil, nil)
	blocked := taskGraphAddTask(t, sysPool, f, "blocked", "ready", nil, nil)
	if _, err := svc.AddDependencies(f.ctx(), f.wsID, blocked, []uuid.UUID{blocker}, f.actor()); err != nil {
		t.Fatalf("add blocking edge: %v", err)
	}
	pub.take()
	elig, err := svc.CheckStartEligibility(f.ctx(), f.wsID, blocked)
	if err != nil {
		t.Fatalf("eligibility: %v", err)
	}
	if elig.OverrideToken == "" {
		t.Fatal("expected an override token for an unfinished dependency")
	}
	if _, err := svc.RecordStartOverride(f.ctx(), f.wsID, blocked, elig.OverrideToken, "ship it", f.actor()); err != nil {
		t.Fatalf("record override: %v", err)
	}
	overridden := filterDepsEvents(pub.take(), TaskGraphBoardKindStartOverride)
	if len(overridden) != 1 {
		t.Fatalf("start_override events = %d, want 1", len(overridden))
	}
	if overridden[0].payload.TaskID != blocked.String() || overridden[0].payload.Note != "ship it" {
		t.Fatalf("start_override payload = %+v", overridden[0].payload)
	}
	if len(overridden[0].payload.UnfinishedDependencyIDs) != 1 ||
		overridden[0].payload.UnfinishedDependencyIDs[0] != blocker.String() {
		t.Fatalf("unfinished deps = %+v", overridden[0].payload.UnfinishedDependencyIDs)
	}
	if len(overridden[0].payload.Unfinished) != 1 || overridden[0].payload.Unfinished[0].Title != "blocker" {
		t.Fatalf("unfinished endpoints = %+v", overridden[0].payload.Unfinished)
	}
}

func TestTaskGraphHandlerIdempotentReplayPublishesOnce(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	pub := &taskGraphRecordingPublisher{}
	svc, err := NewTaskGraphService(appPool, WithTaskGraphEventPublisher(pub))
	if err != nil {
		t.Fatal(err)
	}
	handler := NewTaskGraphHandler(svc)
	taskA := taskGraphAddTask(t, sysPool, f, "A", "ready", nil, nil)
	taskB := taskGraphAddTask(t, sysPool, f, "B", "ready", nil, nil)

	req := &taskv1.AddTaskDependenciesRequest{
		WorkspaceId:      f.wsID.String(),
		TaskId:           taskB.String(),
		DependsOnTaskIds: []string{taskA.String()},
		IdempotencyKey:   "idem-deps-sse-1",
	}
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := handler.AddTaskDependencies(f.ctx(), connect.NewRequest(req))
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if resp.Msg.GetGraph() == nil {
			t.Fatalf("attempt %d: nil graph", attempt)
		}
	}
	events := filterDepsEvents(pub.take(), TaskGraphBoardKindDependenciesChanged)
	if len(events) != 1 {
		t.Fatalf("published %d dependency events across idempotent replay, want 1", len(events))
	}
	if events[0].payload.TaskID != taskB.String() {
		t.Fatalf("event task = %q", events[0].payload.TaskID)
	}
}
