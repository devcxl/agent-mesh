package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
)

type boardStub struct {
	taskv1connect.UnimplementedTaskBoardServiceHandler

	mu         sync.Mutex
	tasks      []*taskv1.Task
	moveReq    *taskv1.MoveTaskRequest
	listReqs   []*taskv1.ListTasksRequest
	startReq   *taskv1.StartTaskSessionRequest
	archiveReq *taskv1.ArchiveTaskRequest
	eventReq   *taskv1.ListTaskEventsRequest
	createReq  *taskv1.CreateTaskRequest
	updateReq  *taskv1.UpdateTaskRequest
	moveErr    error
	startErr   error
	startResp  *taskv1.StartTaskSessionResponse
}

func (b *boardStub) ListTasks(_ context.Context, req *connect.Request[taskv1.ListTasksRequest]) (*connect.Response[taskv1.ListTasksResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listReqs = append(b.listReqs, req.Msg)
	return connect.NewResponse(&taskv1.ListTasksResponse{Tasks: b.tasks}), nil
}

func (b *boardStub) MoveTask(_ context.Context, req *connect.Request[taskv1.MoveTaskRequest]) (*connect.Response[taskv1.MoveTaskResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.moveReq = req.Msg
	if b.moveErr != nil {
		return nil, b.moveErr
	}
	return connect.NewResponse(&taskv1.MoveTaskResponse{
		Task: &taskv1.Task{
			Id:       req.Msg.GetTaskId(),
			ColumnId: req.Msg.GetTargetColumnId(),
			Position: req.Msg.GetPosition(),
			Title:    "Moved",
		},
		Rebalanced:       true,
		AutoStarted:      true,
		StartedSessionId: "s-1",
	}), nil
}

func (b *boardStub) StartTaskSession(_ context.Context, req *connect.Request[taskv1.StartTaskSessionRequest]) (*connect.Response[taskv1.StartTaskSessionResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startReq = req.Msg
	if b.startErr != nil {
		return nil, b.startErr
	}
	if b.startResp != nil {
		return connect.NewResponse(b.startResp), nil
	}
	return connect.NewResponse(&taskv1.StartTaskSessionResponse{
		SessionId:           "s-9",
		SessionStatus:       "running",
		WorktreeId:          "wt-1",
		DeviceId:            "dev-1",
		Task:                &taskv1.Task{Id: req.Msg.GetTaskId(), ActiveSessionId: "s-9"},
		ExecutionDeadlineAt: timestamppb.New(timestamppb.Now().AsTime()),
	}), nil
}

func (b *boardStub) ArchiveTask(_ context.Context, req *connect.Request[taskv1.ArchiveTaskRequest]) (*connect.Response[taskv1.ArchiveTaskResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.archiveReq = req.Msg
	return connect.NewResponse(&taskv1.ArchiveTaskResponse{Task: &taskv1.Task{
		Id:         req.Msg.GetTaskId(),
		ArchivedAt: timestamppb.Now(),
	}}), nil
}

func (b *boardStub) ListTaskEvents(_ context.Context, req *connect.Request[taskv1.ListTaskEventsRequest]) (*connect.Response[taskv1.ListTaskEventsResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.eventReq = req.Msg
	return connect.NewResponse(&taskv1.ListTaskEventsResponse{
		Events: []*taskv1.TaskEvent{{
			Id:           "e1",
			TaskId:       req.Msg.GetTaskId(),
			EventType:    taskv1.TaskEventType_TASK_EVENT_TYPE_MOVED,
			FromColumnId: "c1",
			ToColumnId:   "c2",
			CreatedAt:    timestamppb.Now(),
		}},
		NextPageToken: "next",
	}), nil
}

func (b *boardStub) CreateTask(_ context.Context, req *connect.Request[taskv1.CreateTaskRequest]) (*connect.Response[taskv1.CreateTaskResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.createReq = req.Msg
	return connect.NewResponse(&taskv1.CreateTaskResponse{Task: &taskv1.Task{
		Id:       "t-new",
		ColumnId: req.Msg.GetColumnId(),
		Title:    req.Msg.GetTitle(),
		Priority: req.Msg.GetPriority(),
	}}), nil
}

func (b *boardStub) UpdateTask(_ context.Context, req *connect.Request[taskv1.UpdateTaskRequest]) (*connect.Response[taskv1.UpdateTaskResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.updateReq = req.Msg
	task := &taskv1.Task{Id: req.Msg.GetTaskId(), ColumnId: "c1", Title: "unchanged", Priority: taskv1.TaskPriority_TASK_PRIORITY_P2}
	if req.Msg.Title != nil {
		task.Title = req.Msg.GetTitle()
	}
	if req.Msg.Description != nil {
		task.Description = req.Msg.GetDescription()
	}
	if req.Msg.Priority != nil {
		task.Priority = req.Msg.GetPriority()
	}
	if req.Msg.DueAt != nil {
		task.DueAt = req.Msg.GetDueAt()
	}
	if req.Msg.ReviewNote != nil {
		task.ReviewNote = req.Msg.GetReviewNote()
	}
	return connect.NewResponse(&taskv1.UpdateTaskResponse{Task: task}), nil
}

func newBoardStubClient(t *testing.T, stub *boardStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := taskv1connect.NewTaskBoardServiceHandler(stub)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMoveTaskSendsPositionAndMapsResult(t *testing.T) {
	stub := &boardStub{}
	c := newBoardStubClient(t, stub)
	ctx := context.Background()

	res, err := c.MoveTask(ctx, "ws-1", "t1", "c2", "1500.0000000000", true, "idem-1")
	if err != nil {
		t.Fatal(err)
	}
	req := stub.moveReq
	if req.GetPosition() != "1500.0000000000" || !req.GetWipOverrideConfirmed() || req.GetIdempotencyKey() != "idem-1" {
		t.Fatalf("request = %+v", req)
	}
	if len(stub.listReqs) != 0 {
		t.Fatal("explicit position must not trigger a tail lookup")
	}
	if !res.Rebalanced || !res.AutoStarted || res.StartedSessionID != "s-1" || res.Task.ColumnID != "c2" {
		t.Fatalf("result = %+v", res)
	}
}

func TestMoveTaskEmptyPositionComputesAppendFromColumnTail(t *testing.T) {
	stub := &boardStub{tasks: []*taskv1.Task{
		{Id: "a", ColumnId: "c2", Position: "1000.0000000000"},
		{Id: "b", ColumnId: "c2", Position: "3000.0000000000"},
		{Id: "self", ColumnId: "c2", Position: "4000.0000000000"},
	}}
	c := newBoardStubClient(t, stub)

	if _, err := c.MoveTask(context.Background(), "ws-1", "self", "c2", "", false, ""); err != nil {
		t.Fatal(err)
	}
	if len(stub.listReqs) != 1 {
		t.Fatalf("expected one tail lookup, got %d", len(stub.listReqs))
	}
	if col := stub.listReqs[0].GetColumnId(); col != "c2" {
		t.Fatalf("tail lookup column = %q", col)
	}
	if got := stub.moveReq.GetPosition(); got != "4000.0000000000" {
		t.Fatalf("computed append position = %q", got)
	}
}

func TestMoveTaskWIPErrorIsTyped(t *testing.T) {
	stub := &boardStub{moveErr: connect.NewError(connect.CodeFailedPrecondition, errors.New("orchestrator: target column WIP limit reached"))}
	c := newBoardStubClient(t, stub)

	_, err := c.MoveTask(context.Background(), "ws-1", "t1", "c2", "1500", false, "")
	if !IsWIPLimitExceeded(err) {
		t.Fatalf("expected WIP error, got %v", err)
	}
}

func TestStartArchiveEventsAndCreateMapping(t *testing.T) {
	stub := &boardStub{}
	c := newBoardStubClient(t, stub)
	ctx := context.Background()

	start, err := c.StartTaskSession(ctx, "ws-1", "t1", "agent-1", "wt-1", "dev-1", "5.000000", "idem-start", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if stub.startReq.GetAgentId() != "agent-1" || stub.startReq.GetPreferredDeviceId() != "dev-1" ||
		stub.startReq.GetMaxBudgetUsd() != "5.000000" || stub.startReq.GetIdempotencyKey() != "idem-start" {
		t.Fatalf("start request = %+v", stub.startReq)
	}
	if start.SessionID != "s-9" || start.SessionStatus != "running" || start.Task.ActiveSessionID != "s-9" || start.ExecutionDeadlineAt.IsZero() ||
		start.WorktreeID != "wt-1" || start.DeviceID != "dev-1" {
		t.Fatalf("start result = %+v", start)
	}

	task, err := c.ArchiveTask(ctx, "ws-1", "t1", false, "idem-archive")
	if err != nil {
		t.Fatal(err)
	}
	if stub.archiveReq.GetTaskId() != "t1" || stub.archiveReq.GetUnarchive() || stub.archiveReq.GetIdempotencyKey() != "idem-archive" {
		t.Fatalf("archive request = %+v", stub.archiveReq)
	}
	if task.ID != "t1" {
		t.Fatalf("archive task = %+v", task)
	}

	page, err := c.ListTaskEvents(ctx, "ws-1", "t1", "")
	if err != nil {
		t.Fatal(err)
	}
	if stub.eventReq.GetPageSize() != 50 || stub.eventReq.GetTaskId() != "t1" {
		t.Fatalf("events request = %+v", stub.eventReq)
	}
	if len(page.Events) != 1 || page.Events[0].EventType != "TASK_EVENT_TYPE_MOVED" || page.NextPageToken != "next" {
		t.Fatalf("events page = %+v", page)
	}

	created, err := c.CreateTask(ctx, CreateTaskInput{
		WorkspaceID:    "ws-1",
		ColumnID:       "c1",
		Title:          "New",
		Priority:       "P1",
		TagIDs:         []string{"tag-1"},
		IdempotencyKey: "idem-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	if stub.createReq.GetPriority() != taskv1.TaskPriority_TASK_PRIORITY_P1 || len(stub.createReq.GetTagIds()) != 1 {
		t.Fatalf("create request = %+v", stub.createReq)
	}
	if created.ID != "t-new" || created.Priority != "TASK_PRIORITY_P1" {
		t.Fatalf("created task = %+v", created)
	}
}

func TestStartTaskSessionMapsQueuedAndReused(t *testing.T) {
	stub := &boardStub{startResp: &taskv1.StartTaskSessionResponse{
		SessionId:         "s-queued",
		SessionStatus:     "queued",
		Task:              &taskv1.Task{Id: "t1"},
		Queued:            true,
		QueuedSessionId:   "s-queued",
		QueueReason:       "device_offline",
		Reused:            true,
		ExistingSessionId: "s-queued",
	}}
	c := newBoardStubClient(t, stub)

	res, err := c.StartTaskSession(context.Background(), "ws-1", "t1", "agent-1", "", "", "", "idem-q", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Queued || res.QueuedSessionID != "s-queued" || res.QueueReason != "device_offline" {
		t.Fatalf("queued result = %+v", res)
	}
	if !res.Reused || res.ExistingSessionID != "s-queued" || res.SessionID != "s-queued" {
		t.Fatalf("reused result = %+v", res)
	}
	if res.Task.ID != "t1" {
		t.Fatalf("task = %+v", res.Task)
	}
}

func TestUpdateTaskSendsOnlyChangedOptionalFields(t *testing.T) {
	stub := &boardStub{}
	c := newBoardStubClient(t, stub)
	due := time.Date(2026, 1, 9, 15, 4, 5, 0, time.UTC)

	title, priority, note := "Renamed", "P1", "needs tests"
	got, err := c.UpdateTask(context.Background(), "ws-1", "t1", UpdateTaskPatch{
		Title:      &title,
		Priority:   &priority,
		DueAt:      &due,
		ReviewNote: &note,
	}, "idem-update")
	if err != nil {
		t.Fatal(err)
	}
	req := stub.updateReq
	if req.GetIdempotencyKey() != "idem-update" || req.GetWorkspaceId() != "ws-1" || req.GetTaskId() != "t1" {
		t.Fatalf("request ids = %+v", req)
	}
	if req.Title == nil || req.GetTitle() != "Renamed" || req.Priority == nil || req.GetPriority() != taskv1.TaskPriority_TASK_PRIORITY_P1 {
		t.Fatalf("request optionals = %+v", req)
	}
	if req.Description != nil || req.AssigneeAgentId != nil || req.WorktreeId != nil || req.PreferredDeviceId != nil {
		t.Fatalf("unchanged optionals were sent: %+v", req)
	}
	if req.DueAt == nil || !req.GetDueAt().AsTime().Equal(due) || req.ReviewNote == nil || req.GetReviewNote() != "needs tests" {
		t.Fatalf("due/review = %+v", req)
	}
	if got.Title != "Renamed" || got.Priority != "TASK_PRIORITY_P1" || !got.DueAt.Equal(due) || got.ReviewNote != "needs tests" {
		t.Fatalf("mapped task = %+v", got)
	}
}

func TestUpdateTaskValidatesBeforeRPC(t *testing.T) {
	stub := &boardStub{}
	c := newBoardStubClient(t, stub)
	ctx := context.Background()

	if _, err := c.UpdateTask(ctx, "ws-1", "t1", UpdateTaskPatch{}, ""); err == nil {
		t.Fatal("empty patch must fail")
	}
	empty := "   "
	if _, err := c.UpdateTask(ctx, "ws-1", "t1", UpdateTaskPatch{Title: &empty}, ""); err == nil {
		t.Fatal("blank title must fail")
	}
	bad := "P9"
	if _, err := c.UpdateTask(ctx, "ws-1", "t1", UpdateTaskPatch{Priority: &bad}, ""); err == nil {
		t.Fatal("invalid priority must fail")
	}
	now := time.Now().UTC()
	if _, err := c.UpdateTask(ctx, "ws-1", "t1", UpdateTaskPatch{DueAt: &now, ClearDueAt: true}, ""); err == nil {
		t.Fatal("conflicting due_at + clear_due_at must fail")
	}
	if stub.updateReq != nil {
		t.Fatal("validation failures must not reach the Hub")
	}
	cleared, err := c.UpdateTask(ctx, "ws-1", "t1", UpdateTaskPatch{ClearDueAt: true}, "idem-clear")
	if err != nil {
		t.Fatalf("clear due_at: %v", err)
	}
	if !stub.updateReq.GetClearDueAt() || !cleared.DueAt.IsZero() {
		t.Fatalf("clear_due_at req=%+v task=%+v", stub.updateReq, cleared)
	}
}
