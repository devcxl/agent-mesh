package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"connectrpc.com/connect"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
)

type graphStub struct {
	taskv1connect.UnimplementedTaskGraphServiceHandler

	mu       sync.Mutex
	add      *taskv1.AddTaskDependenciesRequest
	remove   *taskv1.RemoveTaskDependencyRequest
	decom    *taskv1.DecomposeTaskRequest
	reject   *taskv1.RejectReviewRequest
	resubmit *taskv1.ResubmitReviewRequest
	deny     bool
}

func sampleGraph() *taskv1.TaskGraph {
	return &taskv1.TaskGraph{
		TaskId: "t1",
		Parent: &taskv1.TaskDependencyRef{TaskId: "p1", Title: "Epic"},
		Dependencies: []*taskv1.TaskDependencyRef{
			{TaskId: "d1", Title: "Dep one", ColumnId: "c1", ColumnCategory: taskv1.ColumnCategory_COLUMN_CATEGORY_ACTIVE},
		},
		Dependents:   []*taskv1.TaskDependencyRef{{TaskId: "t2", Title: "Next"}},
		Subtasks:     []*taskv1.TaskDependencyRef{{TaskId: "s1", Title: "Sub one"}},
		StartAllowed: false,
		StartReason:  "unfinished dependencies",
		UnfinishedDependencies: []*taskv1.TaskDependencyRef{
			{TaskId: "d1", Title: "Dep one", Archived: false},
		},
		OverrideRequired: true,
		OverrideToken:    "tok-1",
	}
}

func (s *graphStub) GetTaskGraph(_ context.Context, req *connect.Request[taskv1.GetTaskGraphRequest]) (*connect.Response[taskv1.GetTaskGraphResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deny {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
	}
	g := sampleGraph()
	g.TaskId = req.Msg.GetTaskId()
	return connect.NewResponse(&taskv1.GetTaskGraphResponse{Graph: g}), nil
}

func (s *graphStub) AddTaskDependencies(_ context.Context, req *connect.Request[taskv1.AddTaskDependenciesRequest]) (*connect.Response[taskv1.AddTaskDependenciesResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add = req.Msg
	return connect.NewResponse(&taskv1.AddTaskDependenciesResponse{
		Graph:          sampleGraph(),
		AddedTaskIds:   []string{"d2"},
		SkippedTaskIds: []string{"d1"},
	}), nil
}

func (s *graphStub) RemoveTaskDependency(_ context.Context, req *connect.Request[taskv1.RemoveTaskDependencyRequest]) (*connect.Response[taskv1.RemoveTaskDependencyResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove = req.Msg
	return connect.NewResponse(&taskv1.RemoveTaskDependencyResponse{Graph: sampleGraph()}), nil
}

func (s *graphStub) DecomposeTask(_ context.Context, req *connect.Request[taskv1.DecomposeTaskRequest]) (*connect.Response[taskv1.DecomposeTaskResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decom = req.Msg
	return connect.NewResponse(&taskv1.DecomposeTaskResponse{
		Created: []*taskv1.TaskDependencyRef{{TaskId: "s1", Title: req.Msg.GetSubtasks()[0].GetTitle()}},
		Graph:   sampleGraph(),
	}), nil
}

func (s *graphStub) RejectReview(_ context.Context, req *connect.Request[taskv1.RejectReviewRequest]) (*connect.Response[taskv1.RejectReviewResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reject = req.Msg
	return connect.NewResponse(&taskv1.RejectReviewResponse{
		Task:              &taskv1.Task{Id: req.Msg.GetTaskId(), ReviewNote: req.Msg.GetReviewNote()},
		NextSessionPrompt: "address the review",
		EventId:           "ev-1",
	}), nil
}

func (s *graphStub) ResubmitReview(_ context.Context, req *connect.Request[taskv1.ResubmitReviewRequest]) (*connect.Response[taskv1.ResubmitReviewResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resubmit = req.Msg
	return connect.NewResponse(&taskv1.ResubmitReviewResponse{Task: &taskv1.Task{Id: req.Msg.GetTaskId()}}), nil
}

func newGraphClient(t *testing.T, stub *graphStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(taskv1connect.NewTaskGraphServiceHandler(stub))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SaveTokens(context.Background(), Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGetTaskGraphMapsSnapshot(t *testing.T) {
	c := newGraphClient(t, &graphStub{})
	g, err := c.GetTaskGraph(context.Background(), "ws-1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	if g.TaskID != "t1" || g.Parent.Title != "Epic" {
		t.Fatalf("graph = %+v", g)
	}
	if len(g.Dependencies) != 1 || g.Dependencies[0].ColumnCategory != "COLUMN_CATEGORY_ACTIVE" {
		t.Fatalf("dependencies = %+v", g.Dependencies)
	}
	if !g.Blocked() || !g.OverrideNeeded || g.OverrideToken != "tok-1" || len(g.Unfinished) != 1 {
		t.Fatalf("gate = %+v", g)
	}
	if len(g.Subtasks) != 1 || len(g.Dependents) != 1 {
		t.Fatalf("tree = %+v", g)
	}
}

func TestAddAndRemoveDependencyForwardIds(t *testing.T) {
	stub := &graphStub{}
	c := newGraphClient(t, stub)
	g, added, skipped, err := c.AddTaskDependencies(context.Background(), "ws-1", "t1", []string{"d2"}, "idem-1")
	if err != nil {
		t.Fatal(err)
	}
	if stub.add.GetTaskId() != "t1" || len(stub.add.GetDependsOnTaskIds()) != 1 || stub.add.GetIdempotencyKey() != "idem-1" {
		t.Fatalf("add request = %+v", stub.add)
	}
	if len(added) != 1 || added[0] != "d2" || len(skipped) != 1 || g.TaskID != "t1" {
		t.Fatalf("add result = %+v / %+v", added, skipped)
	}
	if _, err := c.RemoveTaskDependency(context.Background(), "ws-1", "t1", "d1", "idem-2"); err != nil {
		t.Fatal(err)
	}
	if stub.remove.GetDependsOnTaskId() != "d1" || stub.remove.GetIdempotencyKey() != "idem-2" {
		t.Fatalf("remove request = %+v", stub.remove)
	}
}

func TestDecomposeTaskMapsSpecs(t *testing.T) {
	stub := &graphStub{}
	c := newGraphClient(t, stub)
	graph, created, err := c.DecomposeTask(context.Background(), DecomposeInput{
		WorkspaceID:    "ws-1",
		TaskID:         "t1",
		IdempotencyKey: "idem-3",
		Subtasks: []SubtaskInput{
			{Title: " First ", Priority: "P1"},
			{Title: "Second", DependsOnIndexes: []int32{0}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	specs := stub.decom.GetSubtasks()
	if len(specs) != 2 || specs[0].GetTitle() != "First" || specs[0].GetPriority() != taskv1.TaskPriority_TASK_PRIORITY_P1 {
		t.Fatalf("specs = %+v", specs)
	}
	if len(specs[1].GetDependsOnIndexes()) != 1 || specs[1].GetDependsOnIndexes()[0] != 0 {
		t.Fatalf("dependency indexes = %+v", specs[1].GetDependsOnIndexes())
	}
	if len(created) != 1 || created[0].TaskID != "s1" || graph.TaskID != "t1" {
		t.Fatalf("created = %+v", created)
	}
}

func TestRejectAndResubmitReview(t *testing.T) {
	stub := &graphStub{}
	c := newGraphClient(t, stub)
	res, err := c.RejectReview(context.Background(), "ws-1", "t1", "add tests", "idem-4")
	if err != nil {
		t.Fatal(err)
	}
	if stub.reject.GetReviewNote() != "add tests" || res.NextSessionPrompt != "address the review" || res.Task.ReviewNote != "add tests" {
		t.Fatalf("reject = %+v / %+v", stub.reject, res)
	}
	task, err := c.ResubmitReview(context.Background(), "ws-1", "t1", "idem-5")
	if err != nil {
		t.Fatal(err)
	}
	if stub.resubmit.GetIdempotencyKey() != "idem-5" || task.ID != "t1" {
		t.Fatalf("resubmit = %+v / %+v", stub.resubmit, task)
	}
}

func TestTaskGraphPermissionDeniedIsTyped(t *testing.T) {
	c := newGraphClient(t, &graphStub{deny: true})
	_, err := c.GetTaskGraph(context.Background(), "ws-1", "t1")
	if !IsPermissionDenied(err) {
		t.Fatalf("expected permission error, got %v", err)
	}
}

func TestStartTaskSessionSendsOverrideAndMapsBlocked(t *testing.T) {
	stub := &boardStub{}
	c := newBoardStubClient(t, stub)
	if _, err := c.StartTaskSession(context.Background(), "ws-1", "t1", "", "", "", "", "idem-6", "tok-1", "we know"); err != nil {
		t.Fatal(err)
	}
	req := stub.startReq
	if !req.GetDependencyOverrideConfirmed() || req.GetDependencyOverrideToken() != "tok-1" || req.GetDependencyOverrideNote() != "we know" {
		t.Fatalf("override fields = %+v", req)
	}

	stub.startErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("tagging: 2 unfinished dependencies [a,b]; resend with dependency_override_confirmed"))
	_, err := c.StartTaskSession(context.Background(), "ws-1", "t1", "", "", "", "", "idem-7", "", "")
	if !IsStartBlocked(err) {
		t.Fatalf("expected start-blocked error, got %v", err)
	}
}

func TestIsOfflineError(t *testing.T) {
	if !IsOfflineError(connect.NewError(connect.CodeUnavailable, errors.New("down"))) {
		t.Fatal("unavailable must be offline")
	}
	if !IsOfflineError(context.DeadlineExceeded) {
		t.Fatal("deadline must be offline")
	}
	if IsOfflineError(connect.NewError(connect.CodeInvalidArgument, errors.New("bad"))) {
		t.Fatal("invalid argument is not offline")
	}
	if IsOfflineError(nil) {
		t.Fatal("nil is not offline")
	}
}
