package taskboard

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
)

// ---------------------------------------------------------------------------
// Subtask decomposition and hierarchy
// ---------------------------------------------------------------------------

// DecomposeTask creates children linked by parent_task_id in the parent's board.
func (s *TaskGraphService) DecomposeTask(ctx context.Context, workspaceID, parentID uuid.UUID, specs []SubtaskSpec, actor BoardActor) (Decomposition, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return Decomposition{}, err
	}
	var out Decomposition
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, events, txErr = s.DecomposeTaskTx(ctx, tx, workspaceID, parentID, specs, actor)
		return txErr
	})
	if err != nil {
		return Decomposition{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return out, nil
}

// DecomposeTaskTx creates subtasks inside an existing scoped tx.
func (s *TaskGraphService) DecomposeTaskTx(ctx context.Context, tx pgx.Tx, workspaceID, parentID uuid.UUID, specs []SubtaskSpec, actor BoardActor) (Decomposition, []PendingBoardEvent, error) {
	normalized, err := ValidateSubtaskSpecs(specs)
	if err != nil {
		return Decomposition{}, nil, err
	}
	parent, err := getTaskForUpdateTx(ctx, tx, workspaceID, parentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Decomposition{}, nil, ErrTaskGraphTaskNotFound
		}
		return Decomposition{}, nil, err
	}
	if parent.ArchivedAt != nil {
		return Decomposition{}, nil, ErrTaskArchived
	}
	q := db.New(tx)
	depth, err := q.DepsTaskAncestorDepth(ctx, db.DepsTaskAncestorDepthParams{ID: pgUUID(parentID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		return Decomposition{}, nil, err
	}
	if int(depth)+1 > MaxSubtaskDepth {
		return Decomposition{}, nil, fmt.Errorf("%w: parent depth %d", ErrSubtaskDepthExceeded, depth)
	}
	defaultCol, err := taskGraphDefaultSubtaskColumn(ctx, tx, parent.BoardID)
	if err != nil {
		return Decomposition{}, nil, err
	}
	out := Decomposition{ParentTaskID: parentID, Created: make([]SubtaskNode, 0, len(normalized))}
	var events []PendingBoardEvent
	for i, spec := range normalized {
		colID := defaultCol
		if spec.ColumnID != nil {
			ok, err := taskGraphColumnOnBoard(ctx, tx, parent.BoardID, *spec.ColumnID)
			if err != nil {
				return Decomposition{}, nil, err
			}
			if !ok {
				return Decomposition{}, nil, fmt.Errorf("%w: column %s is not on board %s", ErrDependencyInvalid, spec.ColumnID, parent.BoardID)
			}
			colID = *spec.ColumnID
		}
		pos, err := taskGraphAppendPositionTx(ctx, tx, colID)
		if err != nil {
			return Decomposition{}, nil, err
		}
		childID := connectx.NewUUIDv7()
		var desc *string
		if spec.Description != "" {
			desc = &spec.Description
		}
		row, err := q.DepsInsertSubtask(ctx, db.DepsInsertSubtaskParams{
			ID:                pgUUID(childID),
			BoardID:           pgUUID(parent.BoardID),
			WorkspaceID:       pgUUID(workspaceID),
			ColumnID:          pgUUID(colID),
			Title:             spec.Title,
			Description:       desc,
			Priority:          spec.Priority,
			Position:          pos.ToPGNumeric(),
			ParentTaskID:      pgUUID(parentID),
			CreatedByUserID:   nullableUUID(actor.UserID),
			CreatedByDeviceID: nullableUUID(actor.DeviceID),
		})
		if err != nil {
			return Decomposition{}, nil, ClassifyDepsDBError(err)
		}
		out.Created = append(out.Created, SubtaskNode{
			TaskID: childID, ParentTaskID: &parentID, Depth: 1, Title: row.Title,
			ColumnID: colID, ColumnCategory: taskGraphColumnCategory(ctx, tx, colID),
		})
		childEventList, err := s.decomposeChildEvents(ctx, tx, workspaceID, parentID, childID, i, actor)
		if err != nil {
			return Decomposition{}, nil, err
		}
		events = append(events, childEventList...)
	}
	for i, spec := range normalized {
		for _, idx := range spec.DependsOn {
			q2 := db.New(tx)
			if _, err := q2.DepsInsertDependency(ctx, db.DepsInsertDependencyParams{
				WorkspaceID: pgUUID(workspaceID), TaskID: pgUUID(out.Created[i].TaskID), DependsOnTaskID: pgUUID(out.Created[idx].TaskID),
			}); err != nil {
				return Decomposition{}, nil, ClassifyDepsDBError(err)
			}
		}
	}
	childIDs := make([]string, 0, len(out.Created))
	for _, c := range out.Created {
		childIDs = append(childIDs, c.TaskID.String())
	}
	ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, parentID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED, nil, nil,
		taskGraphPayload(map[string]any{"kind": "subtasks_created", "parent_task_id": parentID.String(), "subtask_ids": childIDs, "count": len(childIDs)}))
	if err != nil {
		return Decomposition{}, nil, err
	}
	events = append(events, s.taskGraphBoardEvent(workspaceID, TaskGraphBoardKindDecomposed, TaskGraphBoardEventPayload{
		TaskID:       parentID.String(),
		ParentTaskID: parentID.String(),
		Subtasks:     taskGraphBoardRefsFromSubtasks(out.Created),
		SubtaskCount: len(out.Created),
		EventID:      ev.GetId(),
		Actor:        taskGraphBoardActorFromBoard(actor),
		CreatedAt:    taskGraphEventTimestamp(ev),
	}))
	return out, events, nil
}

// ListDirectSubtasks lists immediate children ordered by board position.
func (s *TaskGraphService) ListDirectSubtasks(ctx context.Context, workspaceID, parentID uuid.UUID) ([]SubtaskNode, error) {
	return s.listSubtasks(ctx, workspaceID, parentID, false)
}

// ListTaskTree returns the task and all descendants via recursive CTE.
func (s *TaskGraphService) ListTaskTree(ctx context.Context, workspaceID, rootID uuid.UUID) ([]SubtaskNode, error) {
	return s.listSubtasks(ctx, workspaceID, rootID, true)
}

// GetParentTask returns the immediate parent, or nil for a root task.
func (s *TaskGraphService) GetParentTask(ctx context.Context, workspaceID, taskID uuid.UUID) (*SubtaskNode, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	var out *SubtaskNode
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		if _, err := taskGraphGetTask(ctx, q, workspaceID, taskID); err != nil {
			return err
		}
		row, err := q.DepsGetParentTask(ctx, db.DepsGetParentTaskParams{ID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		out = &SubtaskNode{TaskID: uuidFromPG(row.ID), Title: row.Title, ColumnID: uuidFromPG(row.ColumnID), ColumnCategory: row.ColumnCategory, Archived: row.ArchivedAt.Valid}
		return nil
	})
	return out, err
}

func (s *TaskGraphService) listSubtasks(ctx context.Context, workspaceID, taskID uuid.UUID, recursive bool) ([]SubtaskNode, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	var out []SubtaskNode
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		if recursive {
			rows, err := q.DepsListSubtree(ctx, db.DepsListSubtreeParams{ID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
			if err != nil {
				return err
			}
			out = make([]SubtaskNode, 0, len(rows))
			for _, r := range rows {
				out = append(out, SubtaskNode{TaskID: uuidFromPG(r.ID), ParentTaskID: uuidPtrFromPG(r.ParentTaskID), Depth: int(r.Depth), Title: r.Title, ColumnID: uuidFromPG(r.ColumnID), ColumnCategory: r.ColumnCategory, Archived: r.ArchivedAt.Valid})
			}
			return nil
		}
		rows, err := q.DepsListDirectSubtasks(ctx, db.DepsListDirectSubtasksParams{ParentTaskID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
		if err != nil {
			return err
		}
		out = make([]SubtaskNode, 0, len(rows))
		for _, r := range rows {
			out = append(out, SubtaskNode{TaskID: uuidFromPG(r.ID), ParentTaskID: uuidPtrFromPG(r.ParentTaskID), Depth: 1, Title: r.Title, ColumnID: uuidFromPG(r.ColumnID), ColumnCategory: r.ColumnCategory, Archived: r.ArchivedAt.Valid})
		}
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// Start gating and explicit override
// ---------------------------------------------------------------------------

// CheckStartEligibility reports whether dependencies allow starting a task.
func (s *TaskGraphService) CheckStartEligibility(ctx context.Context, workspaceID, taskID uuid.UUID) (StartEligibility, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return StartEligibility{}, err
	}
	var out StartEligibility
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, txErr = s.CheckStartEligibilityTx(ctx, tx, workspaceID, taskID)
		return txErr
	})
	return out, err
}

// CheckStartEligibilityTx is the consolidation hook for board/session start.
func (s *TaskGraphService) CheckStartEligibilityTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID) (StartEligibility, error) {
	q := db.New(tx)
	task, err := taskGraphGetTask(ctx, q, workspaceID, taskID)
	if err != nil {
		return StartEligibility{}, err
	}
	return taskGraphBuildEligibility(ctx, q, task)
}

// RecordStartOverride audits an explicit override and returns its receipt.
func (s *TaskGraphService) RecordStartOverride(ctx context.Context, workspaceID, taskID uuid.UUID, token, note string, actor BoardActor) (StartOverride, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return StartOverride{}, err
	}
	var out StartOverride
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, events, txErr = s.RecordStartOverrideTx(ctx, tx, workspaceID, taskID, token, note, actor)
		return txErr
	})
	if err != nil {
		return StartOverride{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return out, nil
}

// RecordStartOverrideTx audits an override inside an existing scoped tx.
func (s *TaskGraphService) RecordStartOverrideTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID, token, note string, actor BoardActor) (StartOverride, []PendingBoardEvent, error) {
	if _, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StartOverride{}, nil, ErrTaskGraphTaskNotFound
		}
		return StartOverride{}, nil, err
	}
	q := db.New(tx)
	task, err := taskGraphGetTask(ctx, q, workspaceID, taskID)
	if err != nil {
		return StartOverride{}, nil, err
	}
	elig, err := taskGraphBuildEligibility(ctx, q, task)
	if err != nil {
		return StartOverride{}, nil, err
	}
	if elig.Archived {
		return StartOverride{}, nil, ErrTaskArchived
	}
	if elig.ActiveSessionID != nil {
		return StartOverride{}, nil, ErrTaskBusy
	}
	if len(elig.UnfinishedDependencies) == 0 {
		return StartOverride{}, nil, ErrStartOverrideNotRequired
	}
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(elig.OverrideToken)) != 1 {
		return StartOverride{}, nil, ErrStartOverrideTokenMismatch
	}
	note = NormalizeStartOverrideNote(note)
	unfinished := make([]string, 0, len(elig.UnfinishedDependencies))
	for _, dep := range elig.UnfinishedDependencies {
		unfinished = append(unfinished, dep.TaskID.String())
	}
	ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED, nil, nil,
		taskGraphPayload(map[string]any{
			"kind": TaskGraphEventKindStartOverride, "task_id": taskID.String(), "override_token": token,
			"unfinished_dependency_ids": unfinished, "note": note,
			"confirmed_at": s.now().UTC().Format(time.RFC3339Nano),
		}))
	if err != nil {
		return StartOverride{}, nil, err
	}
	out := StartOverride{TaskID: taskID, Token: token, EventID: uuidFromString(ev.GetId()), UnfinishedDependencies: elig.UnfinishedDependencies, Note: note}
	return out, []PendingBoardEvent{s.taskGraphBoardEvent(workspaceID, TaskGraphBoardKindStartOverride, TaskGraphBoardEventPayload{
		TaskID:                  taskID.String(),
		UnfinishedDependencyIDs: unfinished,
		Unfinished:              taskGraphBoardRefsFromRefs(elig.UnfinishedDependencies),
		Note:                    note,
		EventID:                 ev.GetId(),
		Actor:                   taskGraphBoardActorFromBoard(actor),
		CreatedAt:               taskGraphEventTimestamp(ev),
	})}, nil
}

func taskGraphBuildEligibility(ctx context.Context, q *db.Queries, task db.DepsGetTaskRow) (StartEligibility, error) {
	all, err := taskGraphListRefs(ctx, q, uuidFromPG(task.WorkspaceID), uuidFromPG(task.ID))
	if err != nil {
		return StartEligibility{}, err
	}
	unfinishedRows, err := q.DepsListUnfinishedDependencies(ctx, db.DepsListUnfinishedDependenciesParams{TaskID: task.ID, WorkspaceID: task.WorkspaceID})
	if err != nil {
		return StartEligibility{}, err
	}
	unfinished := make([]DependencyRef, 0, len(unfinishedRows))
	unfinishedIDs := make([]uuid.UUID, 0, len(unfinishedRows))
	for _, r := range unfinishedRows {
		id := uuidFromPG(r.TaskID)
		unfinished = append(unfinished, DependencyRef{TaskID: id, Title: r.Title, ColumnID: uuidFromPG(r.ColumnID), ColumnCategory: r.ColumnCategory, Archived: r.ArchivedAt.Valid})
		unfinishedIDs = append(unfinishedIDs, id)
	}
	elig := StartEligibility{
		TaskID: uuidFromPG(task.ID), Archived: task.ArchivedAt.Valid,
		ActiveSessionID: uuidPtrFromPG(task.ActiveSessionID), ColumnCategory: task.ColumnCategory,
		Dependencies: all, UnfinishedDependencies: unfinished, Reason: "allowed",
	}
	if task.ArchivedAt.Valid {
		elig.Reason = "task_archived"
	} else if elig.ActiveSessionID != nil {
		elig.Reason = "session_active"
	} else if len(unfinished) > 0 {
		elig.Reason = "dependencies_pending"
	}
	elig.Allowed = !elig.Archived && elig.ActiveSessionID == nil && len(unfinished) == 0
	elig.OverrideRequired = !elig.Allowed && !elig.Archived && elig.ActiveSessionID == nil
	if len(unfinishedIDs) > 0 {
		elig.OverrideToken = ComputeStartOverrideToken(elig.TaskID, unfinishedIDs, elig.Archived, elig.ActiveSessionID)
	}
	return elig, nil
}

func (s *TaskGraphService) decomposeChildEvents(ctx context.Context, tx pgx.Tx, workspaceID, parentID, childID uuid.UUID, idx int, actor BoardActor) ([]PendingBoardEvent, error) {
	if _, _, err := insertTaskEventTx(ctx, tx, workspaceID, childID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_CREATED, nil, nil,
		taskGraphPayload(map[string]any{"kind": "subtask_created", "parent_task_id": parentID.String(), "subtask_index": idx})); err != nil {
		return nil, err
	}
	childRow, err := getTaskForUpdateTx(ctx, tx, workspaceID, childID)
	if err != nil {
		return nil, err
	}
	pb, err := taskRowToProto(ctx, tx, workspaceID, childRow)
	if err != nil {
		return nil, err
	}
	// The child card appears via task_upserted; the parent's typed
	// task_decomposed delta is emitted once by DecomposeTaskTx.
	return []PendingBoardEvent{taskGraphTaskUpsertedBoardEvent(pb)}, nil
}

func taskGraphDefaultSubtaskColumn(ctx context.Context, tx pgx.Tx, boardID uuid.UUID) (uuid.UUID, error) {
	var colID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM task_columns
		WHERE board_id = $1
		ORDER BY (category = 'backlog') DESC, (is_default) DESC, position ASC, id ASC
		LIMIT 1`, boardID).Scan(&colID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrColumnNotFound
		}
		return uuid.Nil, err
	}
	return colID, nil
}

func taskGraphColumnOnBoard(ctx context.Context, tx pgx.Tx, boardID, columnID uuid.UUID) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_columns WHERE board_id = $1 AND id = $2)`, boardID, columnID).Scan(&exists)
	return exists, err
}

func taskGraphColumnCategory(ctx context.Context, tx pgx.Tx, columnID uuid.UUID) string {
	var category string
	_ = tx.QueryRow(ctx, `SELECT category FROM task_columns WHERE id = $1`, columnID).Scan(&category)
	return category
}

func taskGraphAppendPositionTx(ctx context.Context, tx pgx.Tx, columnID uuid.UUID) (Position, error) {
	existing, err := listColumnTaskPositionsForUpdateTx(ctx, tx, columnID)
	if err != nil {
		return Position{}, err
	}
	if len(existing) == 0 {
		return PositionFromSlot(0)
	}
	pos, ok := existing[len(existing)-1].Position.AddStep()
	if !ok {
		return Position{}, ErrPositionOverflow
	}
	return pos, nil
}
