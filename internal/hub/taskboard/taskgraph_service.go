package taskboard

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

const (
	defaultDepsQueueLimit      = 50
	maxDepsQueueLimit          = 500
	defaultDepsSessionTimeoutS = int32(300)
)

// ErrNoAgentAvailable is returned when a queued session cannot resolve an agent.
var ErrNoAgentAvailable = errors.New("orchestrator: no agent available to queue task")

// TaskGraphService owns task-dependency orchestration: dependency DAG mutations, subtask
// decomposition, start gating/override, review-reject feedback, device routing
// and the offline queued-session dispatch queue. It intentionally does not
// touch BoardService; consolidation calls the *Tx variants from board/session
// start paths and injects its BoardEventPublisher.
type TaskGraphService struct {
	pool           *pgxpool.Pool
	publisher      BoardEventPublisher
	scopeExtractor ScopeExtractor
	now            func() time.Time
	queueObserver  func(ctx context.Context, queue, state string, size int64)
}

// TaskGraphServiceOption configures TaskGraphService.
type TaskGraphServiceOption func(*TaskGraphService)

// WithTaskGraphEventPublisher injects the board event publisher (gateway.PubSub or InMemory).
func WithTaskGraphEventPublisher(pub BoardEventPublisher) TaskGraphServiceOption {
	return func(s *TaskGraphService) {
		if pub != nil {
			s.publisher = pub
		}
	}
}

// WithTaskGraphScopeExtractor overrides how db.Scope is resolved from ctx.
func WithTaskGraphScopeExtractor(fn ScopeExtractor) TaskGraphServiceOption {
	return func(s *TaskGraphService) {
		if fn != nil {
			s.scopeExtractor = fn
		}
	}
}

// WithTaskGraphClock overrides time.Now (deterministic tests).
func WithTaskGraphClock(now func() time.Time) TaskGraphServiceOption {
	return func(s *TaskGraphService) {
		if now != nil {
			s.now = now
		}
	}
}

// WithTaskGraphQueueObserver registers a callback receiving the queued-session
// backlog observed at the start of each dispatch pass. Implementations must be
// cheap and non-blocking.
func WithTaskGraphQueueObserver(fn func(ctx context.Context, queue, state string, size int64)) TaskGraphServiceOption {
	return func(s *TaskGraphService) {
		if fn != nil {
			s.queueObserver = fn
		}
	}
}

// NewTaskGraphService constructs the dependency/orchestration service.
func NewTaskGraphService(pool *pgxpool.Pool, opts ...TaskGraphServiceOption) (*TaskGraphService, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	s := &TaskGraphService{
		pool:           pool,
		publisher:      NewInMemoryBoardEventPublisher(defaultSubscriberBuffer),
		scopeExtractor: auth.ScopeFromContext,
		now:            time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// Publisher returns the configured board publisher.
func (s *TaskGraphService) Publisher() BoardEventPublisher { return s.publisher }

// actorFromScope builds the mutation actor for a scoped request. Devices act as
// agents on the board, users as themselves.
func (s *TaskGraphService) actorFromScope(scope db.Scope) BoardActor {
	actor := BoardActor{UserID: scope.UserID, DeviceID: scope.DeviceID}
	switch {
	case scope.UserID != nil:
		actor.ActorType = taskv1.ActorType_ACTOR_TYPE_USER
	case scope.DeviceID != nil:
		actor.ActorType = taskv1.ActorType_ACTOR_TYPE_AGENT
	default:
		actor.ActorType = taskv1.ActorType_ACTOR_TYPE_SYSTEM
	}
	return actor
}

func (s *TaskGraphService) scopedWorkspace(ctx context.Context, workspaceID uuid.UUID) (db.Scope, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok || (scope.UserID == nil && scope.DeviceID == nil) {
		return db.Scope{}, ErrTaskGraphUnauthenticated
	}
	if workspaceID == uuid.Nil {
		if scope.WorkspaceID == nil || *scope.WorkspaceID == uuid.Nil {
			return db.Scope{}, db.ErrMissingWorkspaceID
		}
		return scope, nil
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != workspaceID {
		return db.Scope{}, ErrTaskGraphWorkspaceMismatch
	}
	scope.WorkspaceID = &workspaceID
	return scope, nil
}

// resolveReviewWorkspace supports the exact RejectReview signature by using the
// ctx workspace when present, otherwise a system read to bind the RLS GUC.
func (s *TaskGraphService) resolveReviewWorkspace(ctx context.Context, taskID uuid.UUID) (uuid.UUID, db.Scope, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok || (scope.UserID == nil && scope.DeviceID == nil) {
		return uuid.Nil, db.Scope{}, ErrTaskGraphUnauthenticated
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != uuid.Nil {
		return *scope.WorkspaceID, scope, nil
	}
	var ws uuid.UUID
	if err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT workspace_id FROM tasks WHERE id = $1`, taskID).Scan(&ws)
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, db.Scope{}, ErrTaskGraphTaskNotFound
		}
		return uuid.Nil, db.Scope{}, err
	}
	scope.WorkspaceID = &ws
	return ws, scope, nil
}

// ---------------------------------------------------------------------------
// Dependencies
// ---------------------------------------------------------------------------

// AddDependencies appends dependency edges for taskID. IDs are deduplicated,
// sorted and inserted deterministically; cycles are rejected by the DB trigger.
func (s *TaskGraphService) AddDependencies(ctx context.Context, workspaceID, taskID uuid.UUID, dependsOn []uuid.UUID, actor BoardActor) (DependencyChange, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return DependencyChange{}, err
	}
	var change DependencyChange
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		change, events, txErr = s.AddDependenciesTx(ctx, tx, workspaceID, taskID, dependsOn, actor)
		return txErr
	})
	if err != nil {
		return DependencyChange{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return change, nil
}

// AddDependenciesTx executes the mutation inside an existing scoped tx.
func (s *TaskGraphService) AddDependenciesTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID, dependsOn []uuid.UUID, actor BoardActor) (DependencyChange, []PendingBoardEvent, error) {
	ids, err := NormalizeDependencyIDs(taskID, dependsOn)
	if err != nil {
		return DependencyChange{}, nil, err
	}
	// Lock the task row: StartTaskSession holds the same lock while it checks
	// eligibility and claims the session, so an edge can never slip in between.
	if err := lockDepsTaskTx(ctx, tx, workspaceID, taskID); err != nil {
		return DependencyChange{}, nil, err
	}
	q := db.New(tx)
	task, err := taskGraphGetTask(ctx, q, workspaceID, taskID)
	if err != nil {
		return DependencyChange{}, nil, err
	}
	if task.ArchivedAt.Valid {
		return DependencyChange{}, nil, ErrTaskArchived
	}
	change := DependencyChange{TaskID: taskID, Added: []uuid.UUID{}, Removed: []uuid.UUID{}, Skipped: []uuid.UUID{}}
	if len(ids) > 0 {
		pgIDs := make([]pgtype.UUID, 0, len(ids))
		for _, id := range ids {
			pgIDs = append(pgIDs, pgUUID(id))
		}
		count, err := q.DepsCountTasksInWorkspace(ctx, db.DepsCountTasksInWorkspaceParams{WorkspaceID: pgUUID(workspaceID), TaskIds: pgIDs})
		if err != nil {
			return DependencyChange{}, nil, err
		}
		if count != int64(len(ids)) {
			return DependencyChange{}, nil, ErrDependencyNotFound
		}
	}
	for _, id := range ids {
		rows, err := q.DepsInsertDependency(ctx, db.DepsInsertDependencyParams{
			WorkspaceID: pgUUID(workspaceID), TaskID: pgUUID(taskID), DependsOnTaskID: pgUUID(id),
		})
		if err != nil {
			return DependencyChange{}, nil, ClassifyDepsDBError(err)
		}
		if rows == 0 {
			change.Skipped = append(change.Skipped, id)
		} else {
			change.Added = append(change.Added, id)
		}
	}
	change.Edges, err = taskGraphListRefs(ctx, q, workspaceID, taskID)
	if err != nil {
		return DependencyChange{}, nil, err
	}
	var events []PendingBoardEvent
	if len(change.Added) > 0 {
		ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor,
			taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED, nil, nil,
			taskGraphPayload(map[string]any{
				"kind":       TaskGraphEventKindDependenciesAdded,
				"task_id":    taskID.String(),
				"added":      uuidStrings(change.Added),
				"skipped":    uuidStrings(change.Skipped),
				"edge_count": len(change.Edges),
				"summary":    fmt.Sprintf("added %d dependency edge(s)", len(change.Added)),
			}))
		if err != nil {
			return DependencyChange{}, nil, err
		}
		// Exactly one typed delta per committed mutation; the durable task_events
		// row above stays for audit/replay and is not re-emitted as a board delta.
		events = append(events, s.taskGraphBoardEvent(workspaceID, TaskGraphBoardKindDependenciesChanged, TaskGraphBoardEventPayload{
			TaskID:       taskID.String(),
			Change:       TaskGraphBoardChangeAdded,
			Added:        taskGraphBoardRefsAdded(change.Edges, change.Added),
			Dependencies: taskGraphBoardRefsFromRefs(change.Edges),
			EdgeCount:    len(change.Edges),
			GraphVersion: taskGraphVersion(taskID, change.Edges),
			EventID:      ev.GetId(),
			Actor:        taskGraphBoardActorFromBoard(actor),
			CreatedAt:    taskGraphEventTimestamp(ev),
		}))
	}
	return change, events, nil
}

// RemoveDependency deletes one edge.
func (s *TaskGraphService) RemoveDependency(ctx context.Context, workspaceID, taskID, dependsOn uuid.UUID, actor BoardActor) (DependencyChange, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return DependencyChange{}, err
	}
	var change DependencyChange
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		change, events, txErr = s.RemoveDependencyTx(ctx, tx, workspaceID, taskID, dependsOn, actor)
		return txErr
	})
	if err != nil {
		return DependencyChange{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return change, nil
}

// RemoveDependencyTx deletes one edge inside an existing scoped tx.
func (s *TaskGraphService) RemoveDependencyTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID, dependsOn uuid.UUID, actor BoardActor) (DependencyChange, []PendingBoardEvent, error) {
	if err := lockDepsTaskTx(ctx, tx, workspaceID, taskID); err != nil {
		return DependencyChange{}, nil, err
	}
	q := db.New(tx)
	if _, err := taskGraphGetTask(ctx, q, workspaceID, taskID); err != nil {
		return DependencyChange{}, nil, err
	}
	before, err := taskGraphListRefs(ctx, q, workspaceID, taskID)
	if err != nil {
		return DependencyChange{}, nil, err
	}
	rows, err := q.DepsDeleteDependency(ctx, db.DepsDeleteDependencyParams{
		WorkspaceID: pgUUID(workspaceID), TaskID: pgUUID(taskID), DependsOnTaskID: pgUUID(dependsOn),
	})
	if err != nil {
		return DependencyChange{}, nil, err
	}
	if rows == 0 {
		return DependencyChange{}, nil, ErrDependencyNotFound
	}
	change := DependencyChange{TaskID: taskID, Removed: []uuid.UUID{dependsOn}}
	var err2 error
	change.Edges, err2 = taskGraphListRefs(ctx, q, workspaceID, taskID)
	if err2 != nil {
		return DependencyChange{}, nil, err2
	}
	removedRefs := make([]TaskGraphBoardRef, 0, 1)
	for _, ref := range before {
		if ref.TaskID == dependsOn {
			removedRefs = append(removedRefs, taskGraphBoardRefsFromRefs([]DependencyRef{ref})...)
			break
		}
	}
	ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED, nil, nil,
		taskGraphPayload(map[string]any{
			"kind":       TaskGraphEventKindDependenciesRemoved,
			"task_id":    taskID.String(),
			"removed":    uuidStrings(change.Removed),
			"edge_count": len(change.Edges),
			"summary":    "removed 1 dependency edge",
		}))
	if err != nil {
		return DependencyChange{}, nil, err
	}
	return change, []PendingBoardEvent{s.taskGraphBoardEvent(workspaceID, TaskGraphBoardKindDependenciesChanged, TaskGraphBoardEventPayload{
		TaskID:               taskID.String(),
		Change:               TaskGraphBoardChangeRemoved,
		RemovedDependencyIDs: uuidStrings(change.Removed),
		Removed:              removedRefs,
		Dependencies:         taskGraphBoardRefsFromRefs(change.Edges),
		EdgeCount:            len(change.Edges),
		GraphVersion:         taskGraphVersion(taskID, change.Edges),
		EventID:              ev.GetId(),
		Actor:                taskGraphBoardActorFromBoard(actor),
		CreatedAt:            taskGraphEventTimestamp(ev),
	})}, nil
}

// ListDependencies returns direct prerequisites.
func (s *TaskGraphService) ListDependencies(ctx context.Context, workspaceID, taskID uuid.UUID) ([]DependencyRef, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	var out []DependencyRef
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, txErr = taskGraphListRefs(ctx, db.New(tx), workspaceID, taskID)
		return txErr
	})
	return out, err
}

// ListDependents returns tasks that directly depend on taskID.
func (s *TaskGraphService) ListDependents(ctx context.Context, workspaceID, taskID uuid.UUID) ([]DependencyRef, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	var out []DependencyRef
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := db.New(tx).DepsListDependents(ctx, db.DepsListDependentsParams{DependsOnTaskID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
		if err != nil {
			return err
		}
		out = make([]DependencyRef, 0, len(rows))
		for _, r := range rows {
			out = append(out, DependencyRef{TaskID: uuidFromPG(r.TaskID), Title: r.Title, ColumnID: uuidFromPG(r.ColumnID), ColumnCategory: r.ColumnCategory, Archived: r.ArchivedAt.Valid})
		}
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// Review reject / resubmit loop
// ---------------------------------------------------------------------------

// RejectReview writes review_note + review_rejected event and returns the
// prompt/context to inject when the task is started again.
func (s *TaskGraphService) RejectReview(ctx context.Context, taskID uuid.UUID, note string, actor BoardActor) (ReviewRejection, error) {
	workspaceID, scope, err := s.resolveReviewWorkspace(ctx, taskID)
	if err != nil {
		return ReviewRejection{}, err
	}
	var out ReviewRejection
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, events, txErr = s.RejectReviewTx(ctx, tx, workspaceID, taskID, note, actor)
		return txErr
	})
	if err != nil {
		return ReviewRejection{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return out, nil
}

// RejectReviewTx is the consolidation hook for the review-column reject path.
func (s *TaskGraphService) RejectReviewTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID, note string, actor BoardActor) (ReviewRejection, []PendingBoardEvent, error) {
	clean, err := NormalizeReviewNote(note)
	if err != nil {
		return ReviewRejection{}, nil, err
	}
	task, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ReviewRejection{}, nil, ErrTaskGraphTaskNotFound
		}
		return ReviewRejection{}, nil, err
	}
	if task.ArchivedAt != nil {
		return ReviewRejection{}, nil, ErrTaskArchived
	}
	q := db.New(tx)
	if _, err := q.DepsUpdateReviewNote(ctx, db.DepsUpdateReviewNoteParams{ID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID), ReviewNote: &clean}); err != nil {
		return ReviewRejection{}, nil, err
	}
	rc := ReviewContext{
		TaskID: taskID, TaskTitle: task.Title, ReviewNote: clean,
		RejectedAt:  s.now().UTC().Format(time.RFC3339Nano),
		Instruction: "Address this feedback, keep unrelated work unchanged, then re-submit the task for review.",
	}
	if task.ParentTaskID != nil {
		rc.ParentTaskID = task.ParentTaskID.String()
	}
	if latest, err := q.DepsLatestSessionForTask(ctx, db.DepsLatestSessionForTaskParams{WorkspaceID: pgUUID(workspaceID), TaskID: pgUUID(taskID)}); err == nil {
		rc.PreviousSession = uuidFromPG(latest.ID).String()
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ReviewRejection{}, nil, err
	}
	prompt := BuildReviewRejectionPrompt(rc)
	contextJSON, err := NewReviewContext(rc)
	if err != nil {
		return ReviewRejection{}, nil, err
	}
	if task.ActiveSessionID != nil {
		// Keep the authoritative row in sync with the board event we broadcast:
		// otherwise the in-memory card clears while the DB still reports the
		// rejected review session as active, and the next FetchBoard resurrects it.
		if _, err := tx.Exec(ctx, `
			UPDATE tasks
			SET active_session_id = NULL
			WHERE id = $1 AND workspace_id = $2`,
			taskID, workspaceID,
		); err != nil {
			return ReviewRejection{}, nil, err
		}
	}
	task.ActiveSessionID = nil
	pb, err := taskRowToProto(ctx, tx, workspaceID, task)
	if err != nil {
		return ReviewRejection{}, nil, err
	}
	pb.ReviewNote = clean
	ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_REVIEW_REJECTED, nil, nil,
		taskGraphPayload(map[string]any{
			"kind": "review_rejected", "task_id": taskID.String(), "review_note": clean,
			"next_session_prompt": prompt, "context": rc, "previous_session_id": rc.PreviousSession,
		}))
	if err != nil {
		return ReviewRejection{}, nil, err
	}
	out := ReviewRejection{TaskID: taskID, ReviewNote: clean, EventID: uuidFromString(ev.GetId()), Prompt: prompt, ContextJSON: contextJSON}
	return out, []PendingBoardEvent{
		taskGraphTaskUpsertedBoardEvent(pb),
		s.taskGraphBoardEvent(workspaceID, TaskGraphBoardKindReviewRejected, TaskGraphBoardEventPayload{
			TaskID:       taskID.String(),
			ParentTaskID: rc.ParentTaskID,
			ReviewNote:   clean,
			EventID:      ev.GetId(),
			Actor:        taskGraphBoardActorFromBoard(actor),
			CreatedAt:    taskGraphEventTimestamp(ev),
		}),
	}, nil
}

// ResubmitForReview clears review_note after the feedback has been addressed.
func (s *TaskGraphService) ResubmitForReview(ctx context.Context, taskID uuid.UUID, actor BoardActor) error {
	workspaceID, scope, err := s.resolveReviewWorkspace(ctx, taskID)
	if err != nil {
		return err
	}
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		events, txErr = s.ResubmitForReviewTx(ctx, tx, workspaceID, taskID, actor)
		return txErr
	})
	if err != nil {
		return err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return nil
}

// ResubmitForReviewTx clears review_note inside an existing scoped tx.
func (s *TaskGraphService) ResubmitForReviewTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID, actor BoardActor) ([]PendingBoardEvent, error) {
	task, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTaskGraphTaskNotFound
		}
		return nil, err
	}
	if task.ReviewNote == nil {
		return nil, nil
	}
	rows, err := db.New(tx).DepsClearReviewNote(ctx, db.DepsClearReviewNoteParams{ID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		return nil, err
	}
	if rows == 0 {
		return nil, nil
	}
	task.ReviewNote = nil
	ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED, nil, nil,
		taskGraphPayload(map[string]any{"kind": TaskGraphEventKindReviewResubmitted, "task_id": taskID.String(), "summary": "review note cleared"}))
	if err != nil {
		return nil, err
	}
	pb, err := taskRowToProto(ctx, tx, workspaceID, task)
	if err != nil {
		return nil, err
	}
	return []PendingBoardEvent{
		taskGraphTaskUpsertedBoardEvent(pb),
		s.taskGraphBoardEvent(workspaceID, TaskGraphBoardKindReviewResubmitted, TaskGraphBoardEventPayload{
			TaskID:    taskID.String(),
			EventID:   ev.GetId(),
			Actor:     taskGraphBoardActorFromBoard(actor),
			CreatedAt: taskGraphEventTimestamp(ev),
		}),
	}, nil
}

// lockDepsTaskTx takes the row lock that serialises dependency mutations with
// the start gate in StartTaskSessionTx (which uses getTaskForUpdateTx).
func lockDepsTaskTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID) error {
	var id uuid.UUID
	err := tx.QueryRow(ctx,
		`SELECT id FROM tasks WHERE id = $1 AND workspace_id = $2 FOR UPDATE`,
		taskID, workspaceID,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTaskGraphTaskNotFound
		}
		return err
	}
	return nil
}

func taskGraphGetTask(ctx context.Context, q *db.Queries, workspaceID, taskID uuid.UUID) (db.DepsGetTaskRow, error) {
	row, err := q.DepsGetTask(ctx, db.DepsGetTaskParams{ID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.DepsGetTaskRow{}, ErrTaskGraphTaskNotFound
		}
		return db.DepsGetTaskRow{}, err
	}
	return row, nil
}

func taskGraphListRefs(ctx context.Context, q *db.Queries, workspaceID, taskID uuid.UUID) ([]DependencyRef, error) {
	rows, err := q.DepsListDependencies(ctx, db.DepsListDependenciesParams{TaskID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		return nil, err
	}
	out := make([]DependencyRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, DependencyRef{TaskID: uuidFromPG(r.TaskID), Title: r.Title, ColumnID: uuidFromPG(r.ColumnID), ColumnCategory: r.ColumnCategory, Archived: r.ArchivedAt.Valid})
	}
	return out, nil
}

func pgUUID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

func nullableUUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgUUID(*id)
}

func nullableUUIDPtr(id *uuid.UUID) pgtype.UUID { return nullableUUID(id) }

func uuidFromPG(id pgtype.UUID) uuid.UUID {
	if !id.Valid {
		return uuid.Nil
	}
	return uuid.UUID(id.Bytes)
}

func uuidPtrFromPG(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	v := uuidFromPG(id)
	return &v
}

func uuidFromString(raw string) uuid.UUID {
	id, _ := uuid.Parse(raw)
	return id
}
