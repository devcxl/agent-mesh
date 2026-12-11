package tagging

import (
	"context"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

type taskTagHarness struct {
	api     *API
	sysPool *pgxpool.Pool
	appPool *pgxpool.Pool
	board   *orchestrator.BoardService
	fixture *apiFixture
}

func newTaskTagHarness(t *testing.T) *taskTagHarness {
	t.Helper()
	api, sysPool, appPool, f := newAPITestHarness(t)
	board, err := orchestrator.NewBoardService(appPool,
		orchestrator.WithBoardScopeExtractor(func(context.Context) (db.Scope, bool) {
			return f.scope(), true
		}))
	if err != nil {
		t.Fatalf("NewBoardService: %v", err)
	}
	return &taskTagHarness{api: api, sysPool: sysPool, appPool: appPool, board: board, fixture: f}
}

func (h *taskTagHarness) listTask(t *testing.T, workspaceID, taskID string) *taskv1.Task {
	t.Helper()
	resp, err := h.board.ListTasks(context.Background(), connect.NewRequest(&taskv1.ListTasksRequest{
		WorkspaceId: workspaceID,
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	for _, task := range resp.Msg.GetTasks() {
		if task.GetId() == taskID {
			return task
		}
	}
	return nil
}

func (h *taskTagHarness) taskEvents(t *testing.T, workspaceID, taskID string) []*taskv1.TaskEvent {
	t.Helper()
	resp, err := h.board.ListTaskEvents(context.Background(), connect.NewRequest(&taskv1.ListTaskEventsRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTaskEvents: %v", err)
	}
	return resp.Msg.GetEvents()
}

func (h *taskTagHarness) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	return countScalar(t, h.sysPool, query, args...)
}

func (h *taskTagHarness) insertTag(t *testing.T, workspaceID uuid.UUID, name string, archived bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO task_tags (id, workspace_id, name, description, is_archived)
			VALUES ($1, $2, $3, 'seeded by test', $4)`, id, workspaceID, name, archived)
		return err
	}); err != nil {
		t.Fatalf("insert tag %s: %v", name, err)
	}
	return id
}

func (h *taskTagHarness) insertForeignTask(t *testing.T, workspaceID uuid.UUID) uuid.UUID {
	t.Helper()
	boardID, columnID, taskID := uuid.New(), uuid.New(), uuid.New()
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO task_boards (id, workspace_id, name) VALUES ($1, $2, 'foreign-board')`,
			boardID, workspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default)
			 VALUES ($1, $2, $3, 'Ready', 'ready', 1000, true)`,
			columnID, boardID, workspaceID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position)
			 VALUES ($1, $2, $3, $4, 'foreign task', 'P2', 1000)`,
			taskID, boardID, workspaceID, columnID)
		return err
	}); err != nil {
		t.Fatalf("insert foreign task: %v", err)
	}
	return taskID
}

func (h *taskTagHarness) insertClassifierLink(t *testing.T, taskID, tagID uuid.UUID) {
	t.Helper()
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO task_tag_links
			(task_id, tag_id, workspace_id, source, confidence, reason)
			VALUES ($1, $2, $3, 'classifier', 0.900, 'classifier link')`,
			taskID, tagID, h.fixture.workspaceID)
		return err
	}); err != nil {
		t.Fatalf("insert classifier link: %v", err)
	}
}

func (h *taskTagHarness) taskUpdatedAt(t *testing.T, taskID uuid.UUID) time.Time {
	t.Helper()
	var updated time.Time
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT updated_at FROM tasks WHERE id = $1`, taskID).Scan(&updated)
	}); err != nil {
		t.Fatalf("load task updated_at: %v", err)
	}
	return updated
}

func TestAPIAddRemoveTaskTagIntegration(t *testing.T) {
	h := newTaskTagHarness(t)
	ctx := context.Background()
	f := h.fixture
	workspaceID, taskID := f.workspaceID.String(), f.taskID.String()

	before := h.taskUpdatedAt(t, f.taskID)

	// 1. A manual add persists a user-sourced link, bumps the task timestamp and
	// records a user tag_added event.
	addResp, err := h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TagId:          f.tagBackend.String(),
		IdempotencyKey: "manual-add-backend-1",
	}))
	if err != nil {
		t.Fatalf("AddTaskTag: %v", err)
	}
	link := addResp.Msg.GetLink()
	if !addResp.Msg.GetCreated() || link.GetTaskId() != taskID || link.GetTagId() != f.tagBackend.String() {
		t.Fatalf("AddTaskTag response = %+v", addResp.Msg)
	}
	if link.GetSource() != taskv1.TagSource_TAG_SOURCE_USER || link.GetTagName() != "backend" {
		t.Fatalf("manual link = %+v, want source=user name=backend", link)
	}
	if !link.GetCreatedAt().IsValid() {
		t.Fatal("manual link has no created_at")
	}

	// The public task read surface the board uses reflects the link.
	task := h.listTask(t, workspaceID, taskID)
	if task == nil {
		t.Fatalf("ListTasks did not return task %s", taskID)
	}
	if len(task.GetTags()) != 1 || task.GetTags()[0].GetTagId() != f.tagBackend.String() ||
		task.GetTags()[0].GetSource() != taskv1.TagSource_TAG_SOURCE_USER {
		t.Fatalf("task tags = %+v, want one user link to backend", task.GetTags())
	}

	events := h.taskEvents(t, workspaceID, taskID)
	if len(events) != 1 || events[0].GetEventType() != taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED {
		t.Fatalf("task events = %+v, want one tag_added", events)
	}
	if events[0].GetActorType() != taskv1.ActorType_ACTOR_TYPE_USER || events[0].GetActorUserId() != f.userID.String() {
		t.Fatalf("tag_added actor = %s/%q, want USER/%s",
			events[0].GetActorType(), events[0].GetActorUserId(), f.userID)
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1 AND tag_id=$2 AND source='user'`,
		f.taskID, f.tagBackend); n != 1 {
		t.Fatalf("user link rows = %d", n)
	}
	if after := h.taskUpdatedAt(t, f.taskID); !after.After(before) {
		t.Fatalf("task updated_at not bumped: before=%s after=%s", before, after)
	}

	// 2. Replaying the idempotency key returns the same response without new
	// side effects; a keyless duplicate is also a no-op.
	replay, err := h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TagId:          f.tagBackend.String(),
		IdempotencyKey: "manual-add-backend-1",
	}))
	if err != nil {
		t.Fatalf("AddTaskTag replay: %v", err)
	}
	if !replay.Msg.GetCreated() || replay.Msg.GetLink().GetTagId() != link.GetTagId() {
		t.Fatalf("replayed add = %+v", replay.Msg)
	}
	duplicate, err := h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       f.tagBackend.String(),
	}))
	if err != nil {
		t.Fatalf("AddTaskTag duplicate: %v", err)
	}
	if duplicate.Msg.GetCreated() {
		t.Fatalf("duplicate add reported created=true: %+v", duplicate.Msg)
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1`, f.taskID); n != 1 {
		t.Fatalf("links after replay/duplicate = %d", n)
	}
	if n := h.count(t, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_added'`, f.taskID); n != 1 {
		t.Fatalf("tag_added events after replay/duplicate = %d", n)
	}

	// 3. A classifier link is promoted to source=user by a manual add.
	h.insertClassifierLink(t, f.taskID, f.tagFrontend)
	promoted, err := h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       f.tagFrontend.String(),
	}))
	if err != nil {
		t.Fatalf("AddTaskTag promote: %v", err)
	}
	if !promoted.Msg.GetCreated() || promoted.Msg.GetLink().GetSource() != taskv1.TagSource_TAG_SOURCE_USER {
		t.Fatalf("promoted add = %+v", promoted.Msg)
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links
		WHERE task_id=$1 AND tag_id=$2 AND source='user' AND classifier_run_id IS NULL`,
		f.taskID, f.tagFrontend); n != 1 {
		t.Fatalf("promoted link rows = %d", n)
	}

	// 4. Archived tags are rejected with FailedPrecondition and leave no link.
	archivedTag := h.insertTag(t, f.workspaceID, "archived-manual", true)
	_, err = h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       archivedTag.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archived add code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1 AND tag_id=$2`, f.taskID, archivedTag); n != 0 {
		t.Fatalf("archived tag link rows = %d", n)
	}

	// 5. Remove deletes the link, bumps the task, and audits the removal.
	removedAt := h.taskUpdatedAt(t, f.taskID)
	removeResp, err := h.api.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       f.tagBackend.String(),
	}))
	if err != nil {
		t.Fatalf("RemoveTaskTag: %v", err)
	}
	if !removeResp.Msg.GetRemoved() || removeResp.Msg.GetTaskId() != taskID || removeResp.Msg.GetTagId() != f.tagBackend.String() {
		t.Fatalf("RemoveTaskTag response = %+v", removeResp.Msg)
	}
	task = h.listTask(t, workspaceID, taskID)
	if task == nil {
		t.Fatalf("ListTasks lost task %s after removal", taskID)
	}
	for _, tag := range task.GetTags() {
		if tag.GetTagId() == f.tagBackend.String() {
			t.Fatalf("removed tag still listed: %+v", task.GetTags())
		}
	}
	if after := h.taskUpdatedAt(t, f.taskID); !after.After(removedAt) {
		t.Fatalf("remove did not bump task updated_at: before=%s after=%s", removedAt, after)
	}
	events = h.taskEvents(t, workspaceID, taskID)
	var removedEvents int
	for _, ev := range events {
		if ev.GetEventType() == taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED {
			removedEvents++
			if ev.GetActorType() != taskv1.ActorType_ACTOR_TYPE_USER {
				t.Fatalf("tag_removed actor = %s, want USER", ev.GetActorType())
			}
		}
	}
	if removedEvents != 1 {
		t.Fatalf("tag_removed events = %d, want 1", removedEvents)
	}

	// 6. Removing an absent link is an idempotent success with removed=false.
	absent, err := h.api.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       f.tagBackend.String(),
	}))
	if err != nil {
		t.Fatalf("RemoveTaskTag absent: %v", err)
	}
	if absent.Msg.GetRemoved() {
		t.Fatalf("absent remove reported removed=true: %+v", absent.Msg)
	}
	if n := h.count(t, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_removed'`, f.taskID); n != 1 {
		t.Fatalf("tag_removed events after absent remove = %d", n)
	}

	// 7. Removing a classifier link is allowed and audited as a manual removal.
	classifierRemove, err := h.api.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       f.tagFrontend.String(),
	}))
	if err != nil {
		t.Fatalf("RemoveTaskTag classifier link: %v", err)
	}
	if !classifierRemove.Msg.GetRemoved() {
		t.Fatalf("classifier link removal = %+v", classifierRemove.Msg)
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1`, f.taskID); n != 0 {
		t.Fatalf("links after all removals = %d", n)
	}
}

func TestAPIAddRemoveTaskTagTenantIsolation(t *testing.T) {
	h := newTaskTagHarness(t)
	ctx := context.Background()
	f := h.fixture

	// A tag owned by another workspace is indistinguishable from a missing tag.
	_, err := h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      f.taskID.String(),
		TagId:       f.otherTag.String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign tag add code = %v, want NotFound", connect.CodeOf(err))
	}
	_, err = h.api.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      f.taskID.String(),
		TagId:       f.otherTag.String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign tag remove code = %v, want NotFound", connect.CodeOf(err))
	}

	// A task owned by another workspace is not visible either.
	foreignTask := h.insertForeignTask(t, f.otherWSID)
	_, err = h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      foreignTask.String(),
		TagId:       f.tagBackend.String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign task add code = %v, want NotFound", connect.CodeOf(err))
	}

	// Requesting another workspace than the authenticated scope is denied
	// before any row is touched.
	_, err = h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: f.otherWSID.String(),
		TaskId:      foreignTask.String(),
		TagId:       f.otherTag.String(),
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("workspace mismatch add code = %v, want PermissionDenied", connect.CodeOf(err))
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE workspace_id = ANY($1)`,
		[]uuid.UUID{f.workspaceID, f.otherWSID}); n != 0 {
		t.Fatalf("isolation denied operations still wrote %d links", n)
	}

	// A workspace viewer can read but not mutate: the RLS write policy rejects
	// both operations with PermissionDenied.
	viewerID := uuid.New()
	if err := db.WithSystemTx(ctx, h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'Tag Viewer')`,
			viewerID, "tag-viewer-"+uuid.NewString()+"@example.invalid"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'viewer')`,
			f.workspaceID, viewerID)
		return err
	}); err != nil {
		t.Fatalf("seed viewer member: %v", err)
	}
	viewerAPI, err := NewAPI(APIConfig{
		Pool: h.appPool,
		ScopeExtractor: func(context.Context) (db.Scope, bool) {
			user, workspace := viewerID, f.workspaceID
			return db.Scope{UserID: &user, WorkspaceID: &workspace}, true
		},
	})
	if err != nil {
		t.Fatalf("NewAPI(viewer): %v", err)
	}
	_, err = viewerAPI.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      f.taskID.String(),
		TagId:       f.tagBackend.String(),
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer AddTaskTag code = %v, want PermissionDenied", connect.CodeOf(err))
	}
	_, err = viewerAPI.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      f.taskID.String(),
		TagId:       f.tagBackend.String(),
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer RemoveTaskTag code = %v, want PermissionDenied", connect.CodeOf(err))
	}
}

func TestAPIAddRemoveTaskTagConcurrent(t *testing.T) {
	h := newTaskTagHarness(t)
	ctx := context.Background()
	f := h.fixture
	workspaceID, taskID := f.workspaceID.String(), f.taskID.String()

	const workers = 8
	addErrs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := h.api.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
				WorkspaceId:    workspaceID,
				TaskId:         taskID,
				TagId:          f.tagBackend.String(),
				IdempotencyKey: "concurrent-add-" + uuid.NewString(),
			}))
			addErrs <- err
		}(i)
	}
	wg.Wait()
	close(addErrs)
	for err := range addErrs {
		if err != nil {
			t.Fatalf("concurrent AddTaskTag: %v", err)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1 AND tag_id=$2`, f.taskID, f.tagBackend); n != 1 {
		t.Fatalf("concurrent add produced %d links, want 1", n)
	}
	if n := h.count(t, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_added'`, f.taskID); n != 1 {
		t.Fatalf("concurrent add produced %d tag_added events, want 1", n)
	}

	removeErrs := make(chan error, workers)
	removedFlags := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := h.api.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
				WorkspaceId:    workspaceID,
				TaskId:         taskID,
				TagId:          f.tagBackend.String(),
				IdempotencyKey: "concurrent-remove-" + uuid.NewString(),
			}))
			removeErrs <- err
			if err == nil {
				removedFlags <- resp.Msg.GetRemoved()
			}
		}()
	}
	wg.Wait()
	close(removeErrs)
	close(removedFlags)
	for err := range removeErrs {
		if err != nil {
			t.Fatalf("concurrent RemoveTaskTag: %v", err)
		}
	}
	var removedTrue int
	for removed := range removedFlags {
		if removed {
			removedTrue++
		}
	}
	if removedTrue != 1 {
		t.Fatalf("concurrent remove reported removed=true %d times, want 1", removedTrue)
	}
	if n := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1`, f.taskID); n != 0 {
		t.Fatalf("concurrent remove left %d links", n)
	}
	if n := h.count(t, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_removed'`, f.taskID); n != 1 {
		t.Fatalf("concurrent remove produced %d tag_removed events, want 1", n)
	}
}
