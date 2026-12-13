package app

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeBoardActions struct {
	mu              sync.Mutex
	moveCalls       int
	moveErr         error
	moveResult      hubclient.MoveTaskResult
	lastPos         string
	lastOverride    bool
	startCalls      int
	startErr        error
	startResult     *hubclient.StartTaskSessionResult
	overrideToken   string
	overrideNote    string
	archiveCalls    int
	archiveErr      error
	events          hubclient.TaskEventPage
	eventsErr       error
	createCalls     int
	created         hubclient.BoardTask
	createErr       error
	lastEventsToken string
	updateCalls     int
	updatePatch     hubclient.UpdateTaskPatch
	updateErr       error
	updated         hubclient.BoardTask
}

func (f *fakeBoardActions) MoveTask(_ context.Context, _, taskID, targetColumnID, position string, wipOverride bool, _ string) (hubclient.MoveTaskResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveCalls++
	f.lastPos = position
	f.lastOverride = wipOverride
	if f.moveErr != nil {
		return hubclient.MoveTaskResult{}, f.moveErr
	}
	res := f.moveResult
	if res.Task.ID == "" {
		res.Task = hubclient.BoardTask{ID: taskID, ColumnID: targetColumnID, Position: position, Title: "moved"}
	}
	return res, nil
}

func (f *fakeBoardActions) StartTaskSession(_ context.Context, _, taskID, _, _, _, _, _, overrideToken, overrideNote string) (hubclient.StartTaskSessionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	f.overrideToken, f.overrideNote = overrideToken, overrideNote
	if f.startErr != nil {
		return hubclient.StartTaskSessionResult{}, f.startErr
	}
	if f.startResult != nil {
		return *f.startResult, nil
	}
	return hubclient.StartTaskSessionResult{
		SessionID: "s-9",
		Task:      hubclient.BoardTask{ID: taskID, ColumnID: "c1", ActiveSessionID: "s-9"},
	}, nil
}

func (f *fakeBoardActions) ArchiveTask(_ context.Context, _, taskID string, _ bool, _ string) (hubclient.BoardTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archiveCalls++
	if f.archiveErr != nil {
		return hubclient.BoardTask{}, f.archiveErr
	}
	return hubclient.BoardTask{ID: taskID}, nil
}

func (f *fakeBoardActions) ListTaskEvents(_ context.Context, _, taskID, pageToken string) (hubclient.TaskEventPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEventsToken = pageToken
	if f.eventsErr != nil {
		return hubclient.TaskEventPage{}, f.eventsErr
	}
	return f.events, nil
}

func (f *fakeBoardActions) CreateTask(_ context.Context, in hubclient.CreateTaskInput) (hubclient.BoardTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if f.createErr != nil {
		return hubclient.BoardTask{}, f.createErr
	}
	if f.created.ID != "" {
		return f.created, nil
	}
	return hubclient.BoardTask{ID: "t-new", ColumnID: in.ColumnID, Title: in.Title}, nil
}

func (f *fakeBoardActions) UpdateTask(_ context.Context, _, taskID string, patch hubclient.UpdateTaskPatch, _ string) (hubclient.BoardTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateCalls++
	f.updatePatch = patch
	if f.updateErr != nil {
		return hubclient.BoardTask{}, f.updateErr
	}
	if f.updated.ID != "" {
		return f.updated, nil
	}
	out := hubclient.BoardTask{ID: taskID, ColumnID: "c1", Title: "updated", Priority: "TASK_PRIORITY_P2"}
	if patch.Title != nil {
		out.Title = *patch.Title
	}
	if patch.Description != nil {
		out.Description = *patch.Description
	}
	if patch.Priority != nil {
		out.Priority = *patch.Priority
	}
	if patch.ReviewNote != nil {
		out.ReviewNote = *patch.ReviewNote
	}
	if patch.DueAt != nil {
		out.DueAt = *patch.DueAt
	}
	return out, nil
}

func (f *fakeBoardActions) startOverride() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.overrideToken, f.overrideNote
}

func (f *fakeBoardActions) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls
}

func (f *fakeBoardActions) snapshot() (int, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.moveCalls, f.lastPos, f.lastOverride
}

func boardStateSnapshot() hubclient.BoardSnapshot {
	return hubclient.BoardSnapshot{
		WorkspaceID: "ws-1", BoardID: "b1", BoardName: "Board",
		Columns: []hubclient.BoardColumn{
			{ID: "c1", Name: "Ready"},
			{ID: "c2", Name: "Review", WIPLimit: 2},
		},
		Tasks: []hubclient.BoardTask{
			{ID: "t1", ColumnID: "c1", Title: "Fix", Priority: "TASK_PRIORITY_P2", Position: "1000.0000000000"},
			{ID: "t2", ColumnID: "c1", Title: "Ship", Priority: "TASK_PRIORITY_P2", Position: "2000.0000000000"},
			{ID: "t3", ColumnID: "c2", Title: "Review", Priority: "TASK_PRIORITY_P2", Position: "1000.0000000000"},
		},
	}
}

func newBoardApp(actions *fakeBoardActions) *App {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	board := &fakeBoard{snap: boardStateSnapshot()}
	a := New(Options{
		Auth:         auth,
		Board:        board,
		BoardActions: actions,
		Approvals:    &fakeApprovals{},
		Cache:        newFakeCache(),
		Now:          func() time.Time { return time.Unix(1000, 0) },
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		panic(err)
	}
	return a
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	// 10s is the CI-safe budget: these waits assert real async transitions,
	// and -race on a loaded runner occasionally needs more than 2s.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestMoveTaskOptimisticThenCommit(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	a.MoveTask("t2", "c2", "t3")

	waitFor(t, "move rpc", func() bool { c, _, _ := actions.snapshot(); return c == 1 })
	_, pos, _ := actions.snapshot()
	if pos != "500.0000000000" {
		t.Fatalf("sent position = %q", pos)
	}
	st := a.State()
	if st.Board.Kanban.Pending("t2") {
		t.Fatal("move should be committed")
	}
	if st.Board.Kanban.Card("t2").ColumnID != "c2" {
		t.Fatalf("card = %+v", st.Board.Kanban.Card("t2"))
	}
}

func TestMoveTaskRollsBackOnError(t *testing.T) {
	actions := &fakeBoardActions{moveErr: errors.New("boom")}
	a := newBoardApp(actions)
	a.MoveTask("t2", "c2", "t3")
	waitFor(t, "rollback", func() bool { return a.State().Board.Kanban.Card("t2").ColumnID == "c1" })
	st := a.State()
	if st.Board.Kanban.Pending("t2") {
		t.Fatal("pending should be cleared after rollback")
	}
	if order := st.Board.Kanban.Column("c1").CardIDs; len(order) != 2 || order[0] != "t1" || order[1] != "t2" {
		t.Fatalf("order after rollback = %v", order)
	}
	if st.Banner == "" {
		t.Fatal("rollback should show a banner")
	}
}

func TestMoveTaskWIPBlockThenOverride(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	a.MoveTask("t2", "c2", "") // fills the last free slot
	waitFor(t, "first move", func() bool {
		c, _, _ := actions.snapshot()
		return c == 1 && a.State().Board.Kanban.Card("t2").ColumnID == "c2"
	})
	a.MoveTask("t1", "c2", "")

	st := a.State()
	if st.Board.Dialog == nil || st.Board.Dialog.Kind != DialogWIPOverride {
		t.Fatalf("dialog = %+v", st.Board.Dialog)
	}
	if calls, _, _ := actions.snapshot(); calls != 1 {
		t.Fatalf("blocked move must not call the Hub: calls=%d", calls)
	}
	if st.Board.Kanban.Card("t1").ColumnID != "c1" {
		t.Fatal("blocked move must not change the card")
	}

	a.ConfirmBoardDialog()
	waitFor(t, "override rpc", func() bool { c, _, _ := actions.snapshot(); return c == 2 })
	_, _, override := actions.snapshot()
	if !override {
		t.Fatal("override move should send wip_override_confirmed")
	}
}

func TestRunTaskConfirmationStartsSession(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	a.RequestRunTask("t1")
	st := a.State()
	if st.Board.Dialog == nil || st.Board.Dialog.Kind != DialogRunTask || st.Board.Dialog.TaskTitle != "Fix" {
		t.Fatalf("dialog = %+v", st.Board.Dialog)
	}
	a.ConfirmBoardDialog()
	waitFor(t, "session start", func() bool {
		actions.mu.Lock()
		defer actions.mu.Unlock()
		return actions.startCalls == 1
	})
	waitFor(t, "focus session", func() bool { return a.State().Session.SessionID == "s-9" })
	if a.State().Tab != TabSessions {
		t.Fatal("starting a session should open the session tab")
	}
}

func TestRunTaskQueuedDoesNotClaimStarted(t *testing.T) {
	actions := &fakeBoardActions{startResult: &hubclient.StartTaskSessionResult{
		SessionID:       "s-q",
		SessionStatus:   "queued",
		Queued:          true,
		QueuedSessionID: "s-q",
		QueueReason:     "device_offline",
		Task:            hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
	}}
	a := newBoardApp(actions)
	a.RequestRunTask("t1")
	a.ConfirmBoardDialog()
	waitFor(t, "queued banner", func() bool {
		return strings.Contains(a.State().Banner, "Queued for a worker")
	})
	st := a.State()
	if strings.Contains(st.Banner, "Started") {
		t.Fatalf("queued run must not claim a start: %q", st.Banner)
	}
	if got := st.Board.Queued["t1"]; got != "s-q" {
		t.Fatalf("queued map = %v, want t1 -> s-q", st.Board.Queued)
	}
	if st.Session.SessionID == "s-q" {
		t.Fatal("a queued run has no live session to open")
	}
}

func TestRunTaskReusedOpensExistingSession(t *testing.T) {
	actions := &fakeBoardActions{startResult: &hubclient.StartTaskSessionResult{
		SessionID:         "s-keep",
		Task:              hubclient.BoardTask{ID: "t1", ColumnID: "c1", ActiveSessionID: "s-keep"},
		Reused:            true,
		ExistingSessionID: "s-keep",
	}}
	a := newBoardApp(actions)
	a.RequestRunTask("t1")
	a.ConfirmBoardDialog()
	waitFor(t, "reused session focused", func() bool { return a.State().Session.SessionID == "s-keep" })
	if !strings.Contains(a.State().Banner, "Reusing existing session") {
		t.Fatalf("banner = %q", a.State().Banner)
	}
}

type fakeQueuedLister struct {
	mu       sync.Mutex
	sessions []hubclient.SessionSummary
	filters  []hubclient.SessionFilter
}

func (f *fakeQueuedLister) ListSessions(_ context.Context, _ string, filter hubclient.SessionFilter) (hubclient.SessionPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filter)
	if filter.Status != hubclient.SessionFilterQueued {
		return hubclient.SessionPage{}, nil
	}
	return hubclient.SessionPage{Sessions: append([]hubclient.SessionSummary(nil), f.sessions...)}, nil
}

func TestBoardRefreshMapsQueuedSessionsAndClearsThem(t *testing.T) {
	lister := &fakeQueuedLister{sessions: []hubclient.SessionSummary{
		{ID: "s-q", TaskID: "t1", Status: "QUEUED"},
		{ID: "s-unlinked", TaskID: "", Status: "QUEUED"},
	}}
	a := New(Options{
		Auth:         &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:        &fakeBoard{snap: boardStateSnapshot()},
		BoardActions: &fakeBoardActions{},
		Approvals:    &fakeApprovals{},
		Sessions:     lister,
		Cache:        newFakeCache(),
		Now:          func() time.Time { return time.Unix(1000, 0) },
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	if got := a.State().Board.Queued["t1"]; got != "s-q" {
		t.Fatalf("queued map = %v, want t1 -> s-q", a.State().Board.Queued)
	}
	if _, ok := a.State().Board.Queued[""]; ok {
		t.Fatal("sessions without a task id must not create a map entry")
	}
	lister.mu.Lock()
	lister.sessions = nil
	lister.mu.Unlock()
	a.RefreshAsync()
	waitFor(t, "queued badge cleared", func() bool {
		return len(a.State().Board.Queued) == 0
	})
	lister.mu.Lock()
	defer lister.mu.Unlock()
	sawQueuedFilter := false
	for _, filter := range lister.filters {
		if filter.Status == hubclient.SessionFilterQueued {
			sawQueuedFilter = true
		}
	}
	if !sawQueuedFilter {
		t.Fatalf("board refresh never requested queued sessions: %+v", lister.filters)
	}
}

func TestArchiveConfirmationRemovesCard(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	a.SelectTask("t1")
	a.RequestArchiveTask("t1")
	a.ConfirmBoardDialog()
	waitFor(t, "archive", func() bool { return a.State().Board.Kanban.Card("t1") == nil })
	if a.State().Board.Events.TaskID != "" {
		t.Fatal("events should clear after archive")
	}
	if a.State().Board.Dialog != nil {
		t.Fatal("dialog should close after confirm")
	}
}

func TestSelectTaskLoadsEvents(t *testing.T) {
	actions := &fakeBoardActions{events: hubclient.TaskEventPage{
		Events: []hubclient.TaskEvent{{ID: "e1", EventType: "TASK_EVENT_TYPE_MOVED"}},
	}}
	a := newBoardApp(actions)
	a.SelectTask("t1")
	waitFor(t, "events", func() bool { return len(a.State().Board.Events.Items) == 1 })
	st := a.State()
	if !st.Board.Kanban.DetailOpen() || st.Board.Events.Items[0].EventType != "TASK_EVENT_TYPE_MOVED" {
		t.Fatalf("events state = %+v", st.Board.Events)
	}
	a.CloseTaskDetail()
	if a.State().Board.Kanban.DetailOpen() || a.State().Board.Events.TaskID != "" {
		t.Fatal("closing the drawer should clear selection and events")
	}
}

func TestOfflineBoardIsReadOnly(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	a.update(func(s *State) { s.Offline = true })
	a.MoveTask("t2", "c2", "")
	if c, _, _ := actions.snapshot(); c != 0 {
		t.Fatal("offline move must not call the Hub")
	}
	if a.State().Board.Kanban.Pending("t2") {
		t.Fatal("offline move must not apply optimistically")
	}
}

func TestQuickCreateTaskAddsCard(t *testing.T) {
	actions := &fakeBoardActions{created: hubclient.BoardTask{ID: "t-new", ColumnID: "c1", Title: "New", Position: "3000.0000000000"}}
	a := newBoardApp(actions)
	a.QuickCreateTask("c1", "  New  ", "desc", "P1")
	waitFor(t, "create", func() bool { return a.State().Board.Kanban.Card("t-new") != nil })
	if actions.createCalls != 1 {
		t.Fatalf("create calls = %d", actions.createCalls)
	}
	a.QuickCreateTask("c1", "   ", "", "")
	if actions.createCalls != 1 {
		t.Fatal("blank title must not call the Hub")
	}
}

func TestBoardStreamEventReconcilesKanban(t *testing.T) {
	a := newBoardApp(&fakeBoardActions{})
	a.applyBoardEvent(hubclient.BoardEvent{
		EventID: "ev-1",
		Kind:    "task.moved",
		Move:    &hubclient.BoardTaskMoved{TaskID: "t2", FromColumnID: "c1", ToColumnID: "c2", Position: "1500.0000000000"},
	})
	st := a.State()
	card := st.Board.Kanban.Card("t2")
	if card == nil || card.ColumnID != "c2" {
		t.Fatalf("card after moved event = %+v", card)
	}
	if order := st.Board.Kanban.Column("c2").CardIDs; len(order) != 2 || order[0] != "t3" || order[1] != "t2" {
		t.Fatalf("c2 order = %v", order)
	}
	if got := st.Board.Snapshot.Tasks[1]; got.ID != "t2" || got.ColumnID != "c2" {
		t.Fatalf("snapshot task = %+v", got)
	}
}

func TestUpdateTaskOptimisticPatchAndCommit(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	a.UpdateTask("t1", "Renamed", "new description", "P1", "2026-01-09", "needs tests")

	waitFor(t, "update rpc", func() bool {
		actions.mu.Lock()
		defer actions.mu.Unlock()
		return actions.updateCalls == 1
	})
	actions.mu.Lock()
	patch := actions.updatePatch
	actions.mu.Unlock()
	if patch.Title == nil || *patch.Title != "Renamed" || patch.Description == nil || *patch.Description != "new description" {
		t.Fatalf("patch title/description = %+v", patch)
	}
	if patch.Priority == nil || *patch.Priority != "TASK_PRIORITY_P1" {
		t.Fatalf("patch priority = %+v", patch.Priority)
	}
	if patch.DueAt == nil || patch.DueAt.Format("2006-01-02") != "2026-01-09" {
		t.Fatalf("patch due = %+v", patch.DueAt)
	}
	if patch.ReviewNote == nil || *patch.ReviewNote != "needs tests" {
		t.Fatalf("patch review note = %+v", patch.ReviewNote)
	}
	waitFor(t, "card committed", func() bool {
		card := a.State().Board.Kanban.Card("t1")
		return card != nil && card.Title == "Renamed" && card.Priority == "TASK_PRIORITY_P1" && card.ReviewNote == "needs tests"
	})
	if !strings.Contains(a.State().Banner, "updated") {
		t.Fatalf("banner = %q", a.State().Banner)
	}
}

func TestUpdateTaskSendsOnlyChangedFields(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	waitFor(t, "board loaded", func() bool { return a.State().Board.Kanban.Card("t1") != nil })
	a.UpdateTask("t1", "Fix", "", "P2", "", "")
	if actions.updateCalls != 0 {
		t.Fatalf("unchanged draft must not call the Hub, calls=%d", actions.updateCalls)
	}
	if !strings.Contains(a.State().Banner, "No changes") {
		t.Fatalf("banner = %q", a.State().Banner)
	}
}

func TestUpdateTaskValidationAndRollback(t *testing.T) {
	actions := &fakeBoardActions{updateErr: errors.New("boom")}
	a := newBoardApp(actions)
	waitFor(t, "board loaded", func() bool { return a.State().Board.Kanban.Card("t1") != nil })
	a.UpdateTask("t1", "   ", "", "P2", "", "")
	if actions.updateCalls != 0 {
		t.Fatal("blank title must not reach the Hub")
	}
	if !strings.Contains(a.State().Banner, "title") {
		t.Fatalf("validation banner = %q", a.State().Banner)
	}

	a.UpdateTask("t1", "Optimistic", "", "P2", "", "")
	waitFor(t, "update failure", func() bool {
		actions.mu.Lock()
		defer actions.mu.Unlock()
		return actions.updateCalls == 1 && strings.Contains(a.State().Banner, "failed")
	})
	waitFor(t, "card rolled back", func() bool {
		card := a.State().Board.Kanban.Card("t1")
		return card != nil && card.Title == "Fix"
	})
}

func TestUpdateTaskRejectsBadDueDate(t *testing.T) {
	actions := &fakeBoardActions{}
	a := newBoardApp(actions)
	waitFor(t, "board loaded", func() bool { return a.State().Board.Kanban.Card("t1") != nil })
	a.UpdateTask("t1", "Fix", "", "P2", "09/01/2026", "")
	if actions.updateCalls != 0 {
		t.Fatal("invalid due date must not reach the Hub")
	}
	if !strings.Contains(a.State().Banner, "YYYY-MM-DD") {
		t.Fatalf("banner = %q", a.State().Banner)
	}
}

func TestQueuedThenReusedBannerSequence(t *testing.T) {
	actions := &fakeBoardActions{startResult: &hubclient.StartTaskSessionResult{
		SessionID: "s-q", SessionStatus: "queued", Queued: true, QueuedSessionID: "s-q",
		QueueReason: "device_offline", Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
	}}
	a := newBoardApp(actions)
	a.RequestRunTask("t1")
	a.ConfirmBoardDialog()
	waitFor(t, "first queued", func() bool { return strings.Contains(a.State().Banner, "Queued for a worker") })
	actions.mu.Lock()
	actions.startResult = &hubclient.StartTaskSessionResult{
		SessionID: "s-q", Reused: true, ExistingSessionID: "s-q",
		Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
	}
	actions.mu.Unlock()
	a.RequestRunTask("t1")
	if a.State().Board.Dialog == nil {
		t.Fatal("second dialog missing")
	}
	a.ConfirmBoardDialog()
	waitFor(t, "reused", func() bool { return strings.Contains(a.State().Banner, "Reusing existing session") })
}
