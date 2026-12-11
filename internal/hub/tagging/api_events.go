package tagging

import (
	"connectrpc.com/connect"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// EventPublisher publishes committed board deltas. gateway.PubSub and the
// in-memory board publisher both satisfy it; tagging only needs Publish.
type EventPublisher interface {
	Publish(ctx context.Context, event protocol.SSEEvent) error
}

// dbActor is the row-level actor persisted with a tag event.
type dbActor struct {
	Type     string
	UserID   *uuid.UUID
	DeviceID *uuid.UUID
}

func actorFromScope(scope db.Scope) dbActor {
	switch {
	case scope.UserID != nil:
		return dbActor{Type: "user", UserID: scope.UserID, DeviceID: scope.DeviceID}
	case scope.DeviceID != nil:
		return dbActor{Type: "device", DeviceID: scope.DeviceID}
	default:
		return dbActor{Type: "system"}
	}
}

func actorProtoType(scope db.Scope) taskv1.ActorType {
	switch {
	case scope.UserID != nil:
		return taskv1.ActorType_ACTOR_TYPE_USER
	case scope.DeviceID != nil:
		return taskv1.ActorType_ACTOR_TYPE_AGENT
	default:
		return taskv1.ActorType_ACTOR_TYPE_SYSTEM
	}
}

// appendTaskEvent inserts one task_events row and returns its proto form.
func appendTaskEvent(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID, taskID uuid.UUID,
	scope db.Scope,
	evType taskv1.TaskEventType,
	payload map[string]any,
) (*taskv1.TaskEvent, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON(raw)
	if !json.Valid(redacted) {
		redacted = []byte("{}")
	}
	evID := uuid.New()
	row, err := db.New(tx).BoardInsertTaskEvent(ctx, db.BoardInsertTaskEventParams{
		ID:            uuidToPG(evID),
		WorkspaceID:   uuidToPG(workspaceID),
		TaskID:        uuidToPG(taskID),
		ActorType:     actorFromScope(scope).Type,
		ActorAgentID:  uuidPtrToPG(nil),
		ActorDeviceID: uuidPtrToPG(scope.DeviceID),
		ActorUserID:   uuidPtrToPG(scope.UserID),
		EventType:     taskEventTypeToDB(evType),
		FromColumnID:  uuidPtrToPG(nil),
		ToColumnID:    uuidPtrToPG(nil),
		Payload:       redacted,
	})
	if err != nil {
		return nil, err
	}
	ev := &taskv1.TaskEvent{
		Id:          pgToUUID(row.ID).String(),
		WorkspaceId: pgToUUID(row.WorkspaceID).String(),
		TaskId:      pgToUUID(row.TaskID).String(),
		ActorType:   actorProtoType(scope),
		EventType:   taskEventTypeFromDB(row.EventType),
		PayloadJson: string(row.Payload),
		CreatedAt:   timestamppb.New(row.CreatedAt.Time),
	}
	if row.ActorUserID.Valid {
		id := pgToUUID(row.ActorUserID)
		ev.ActorUserId = id.String()
	}
	if row.ActorDeviceID.Valid {
		id := pgToUUID(row.ActorDeviceID)
		ev.ActorDeviceId = id.String()
	}
	return ev, nil
}

// publishTaskEvent fans one committed task event out to board subscribers.
func (a *API) publishTaskEvent(ctx context.Context, workspaceID uuid.UUID, ev *taskv1.TaskEvent) {
	publishTaskEvent(ctx, a.publisher, workspaceID, ev)
}

// publishTaskEvent fans one committed task event out to board subscribers. It is
// shared by the review API and the classification worker (auto-applied tags).
func publishTaskEvent(ctx context.Context, publisher EventPublisher, workspaceID uuid.UUID, ev *taskv1.TaskEvent) {
	if publisher == nil || ev == nil || ev.GetCreatedAt() == nil {
		return
	}
	ts := ev.GetCreatedAt().AsTime().UTC()
	cursor := protocol.Cursor{Seq: ts.UnixMicro(), ID: ev.GetId()}
	resp := &taskv1.SubscribeBoardEventsResponse{
		EventId:     cursor.Encode(),
		WorkspaceId: workspaceID.String(),
		Timestamp:   timestamppb.New(ts),
		Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
			TaskEvent: &taskv1.TaskEventAdded{Event: ev},
		},
	}
	raw, err := protojson.Marshal(resp)
	if err != nil {
		return
	}
	_ = publisher.Publish(ctx, protocol.SSEEvent{
		ID:        cursor,
		Topic:     protocol.WorkspaceBoardTopic(workspaceID.String()),
		Kind:      protocol.SSEKindDelta,
		Timestamp: ts,
		Payload:   json.RawMessage(raw),
	})
}

func taskEventTypeToDB(t taskv1.TaskEventType) string {
	switch t {
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED:
		return "tag_added"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED:
		return "tag_removed"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_DISMISSED:
		return "tag_dismissed"
	default:
		return "updated"
	}
}

func taskEventTypeFromDB(raw string) taskv1.TaskEventType {
	switch raw {
	case "tag_added":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED
	case "tag_removed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED
	case "tag_dismissed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_DISMISSED
	default:
		return taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED
	}
}

// mapTaggingError maps tagging domain/database failures onto Connect codes.
func mapTaggingError(err error) error {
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
	case errors.Is(err, ErrUnauthenticated):
		return connect.NewError(connect.CodeUnauthenticated, err)
	case errors.Is(err, ErrWorkspaceMismatch), errors.Is(err, ErrWorkspaceWriteDenied):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, ErrSuggestionNotFound), errors.Is(err, ErrTagNotFound), errors.Is(err, ErrTaskNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrInvalidInput), errors.Is(err, ErrTagCycle):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, ErrTagArchived):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, ErrPolicyConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, ErrPolicyNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy"))
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, errors.New(pgErr.Message))
		case "23503", "23514", "22001":
			return connect.NewError(connect.CodeInvalidArgument, errors.New(pgErr.Message))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}
