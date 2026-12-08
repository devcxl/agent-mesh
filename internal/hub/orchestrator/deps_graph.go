package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// startBlockedError reports the exact unfinished dependency set so the desktop
// UI can render the confirmation dialog without a second round trip.
func startBlockedError(unfinished []DependencyRef) error {
	ids := make([]string, 0, len(unfinished))
	for _, dep := range unfinished {
		ids = append(ids, dep.TaskID.String())
	}
	return fmt.Errorf("%w: %d unfinished dependencies [%s]; resend with dependency_override_confirmed and dependency_override_token to proceed",
		ErrStartBlocked, len(unfinished), strings.Join(ids, ","))
}

// mapTaskGraphError maps domain errors onto Connect codes for the TaskGraph API.
func mapTaskGraphError(err error) error {
	if err == nil {
		return nil
	}
	var connErr *connect.Error
	if errors.As(err, &connErr) {
		return connErr
	}
	switch {
	case errors.Is(err, db.ErrMissingPrincipal), errors.Is(err, db.ErrMissingWorkspaceID):
		return connect.NewError(connect.CodeUnauthenticated, err)
	case errors.Is(err, ErrDepsUnauthenticated):
		return connect.NewError(connect.CodeUnauthenticated, err)
	case errors.Is(err, ErrDepsWorkspaceMismatch):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, ErrDependencyCycle), errors.Is(err, ErrStartBlocked),
		errors.Is(err, ErrTaskArchived), errors.Is(err, ErrTaskBusy),
		errors.Is(err, ErrSubtaskDepthExceeded), errors.Is(err, ErrStartOverrideMissing):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, ErrDepsTaskNotFound), errors.Is(err, ErrDependencyNotFound),
		errors.Is(err, ErrColumnNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrDependencySelf), errors.Is(err, ErrDependencyInvalid),
		errors.Is(err, ErrSubtaskEmpty), errors.Is(err, ErrSubtaskLimit),
		errors.Is(err, ErrSubtaskTitle), errors.Is(err, ErrSubtaskPriority),
		errors.Is(err, ErrSubtaskDependency), errors.Is(err, ErrReviewNoteRequired),
		errors.Is(err, ErrStartOverrideNotRequired), errors.Is(err, ErrStartOverrideTokenMismatch):
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy"))
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, errors.New(pgErr.Message))
		case "23503", "23514":
			return connect.NewError(connect.CodeInvalidArgument, errors.New(pgErr.Message))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}

func buildTaskGraphTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID) (*taskv1.TaskGraph, error) {
	q := db.New(tx)
	task, err := depsGetTask(ctx, q, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	elig, err := depsBuildEligibility(ctx, q, task)
	if err != nil {
		return nil, err
	}
	graph := &taskv1.TaskGraph{
		TaskId:                 taskID.String(),
		StartAllowed:           elig.Allowed,
		StartReason:            elig.Reason,
		OverrideRequired:       elig.OverrideRequired,
		OverrideToken:          elig.OverrideToken,
		Dependencies:           depRefsToProto(elig.Dependencies),
		UnfinishedDependencies: depRefsToProto(elig.UnfinishedDependencies),
	}

	if parent, err := q.DepsGetParentTask(ctx, db.DepsGetParentTaskParams{ID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)}); err == nil {
		graph.Parent = &taskv1.TaskDependencyRef{
			TaskId:         uuidFromPG(parent.ID).String(),
			Title:          parent.Title,
			ColumnId:       uuidFromPG(parent.ColumnID).String(),
			ColumnCategory: columnCategoryToProto(parent.ColumnCategory),
			Archived:       parent.ArchivedAt.Valid,
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	dependents, err := q.DepsListDependents(ctx, db.DepsListDependentsParams{DependsOnTaskID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		return nil, err
	}
	graph.Dependents = make([]*taskv1.TaskDependencyRef, 0, len(dependents))
	for _, r := range dependents {
		graph.Dependents = append(graph.Dependents, &taskv1.TaskDependencyRef{
			TaskId:         uuidFromPG(r.TaskID).String(),
			Title:          r.Title,
			ColumnId:       uuidFromPG(r.ColumnID).String(),
			ColumnCategory: columnCategoryToProto(r.ColumnCategory),
			Archived:       r.ArchivedAt.Valid,
		})
	}

	subtasks, err := q.DepsListDirectSubtasks(ctx, db.DepsListDirectSubtasksParams{ParentTaskID: pgUUID(taskID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		return nil, err
	}
	graph.Subtasks = make([]*taskv1.TaskDependencyRef, 0, len(subtasks))
	for _, r := range subtasks {
		graph.Subtasks = append(graph.Subtasks, &taskv1.TaskDependencyRef{
			TaskId:         uuidFromPG(r.ID).String(),
			Title:          r.Title,
			ColumnId:       uuidFromPG(r.ColumnID).String(),
			ColumnCategory: columnCategoryToProto(r.ColumnCategory),
			Archived:       r.ArchivedAt.Valid,
		})
	}
	return graph, nil
}

func depRefsToProto(refs []DependencyRef) []*taskv1.TaskDependencyRef {
	out := make([]*taskv1.TaskDependencyRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, &taskv1.TaskDependencyRef{
			TaskId:         ref.TaskID.String(),
			Title:          ref.Title,
			ColumnId:       ref.ColumnID.String(),
			ColumnCategory: columnCategoryToProto(ref.ColumnCategory),
			Archived:       ref.Archived,
		})
	}
	return out
}

func subtaskToRef(node SubtaskNode) *taskv1.TaskDependencyRef {
	return &taskv1.TaskDependencyRef{
		TaskId:         node.TaskID.String(),
		Title:          node.Title,
		ColumnId:       node.ColumnID.String(),
		ColumnCategory: columnCategoryToProto(node.ColumnCategory),
		Archived:       node.Archived,
	}
}
