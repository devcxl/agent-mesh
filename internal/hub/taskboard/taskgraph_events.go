package taskboard

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// taskGraphTaskEventBoardEvent wraps an inserted task_events row as a board delta.
// It deliberately reuses BoardEventPublisher and the canonical SSE helpers so
// consolidation can inject gateway.PubSub without orchestrator edits.
func taskGraphTaskEventBoardEvent(ev *taskv1.TaskEvent) PendingBoardEvent {
	ts := time.Now().UTC()
	if ev.GetCreatedAt() != nil {
		ts = ev.GetCreatedAt().AsTime().UTC()
	}
	cursor := protocol.Cursor{Seq: ts.UnixMicro(), ID: ev.GetId()}
	return PendingBoardEvent{
		Kind:   protocol.SSEKindDelta,
		Cursor: cursor,
		Response: &taskv1.SubscribeBoardEventsResponse{
			EventId:     cursor.Encode(),
			WorkspaceId: ev.GetWorkspaceId(),
			Timestamp:   timestamppb.New(ts),
			Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
				TaskEvent: &taskv1.TaskEventAdded{Event: ev},
			},
		},
	}
}

// taskGraphTaskUpsertedBoardEvent publishes the post-mutation task snapshot.
func taskGraphTaskUpsertedBoardEvent(pb *taskv1.Task) PendingBoardEvent {
	ts := time.Now().UTC()
	cursor := protocol.Cursor{Seq: ts.UnixMicro(), ID: uuid.NewString()}
	return PendingBoardEvent{
		Kind:   protocol.SSEKindDelta,
		Cursor: cursor,
		Response: &taskv1.SubscribeBoardEventsResponse{
			EventId:     cursor.Encode(),
			WorkspaceId: pb.GetWorkspaceId(),
			Timestamp:   timestamppb.New(ts),
			Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
				TaskUpserted: &taskv1.TaskUpsertedEvent{Task: pb},
			},
		},
	}
}

// publishDepsEvents fans out committed deps mutations. Callers must publish
// only after the transaction commits; the *Tx variants return PendingBoardEvent
// so consolidation can share its own commit boundary.
func (s *TaskGraphService) publishDepsEvents(ctx context.Context, workspaceID uuid.UUID, events []PendingBoardEvent) {
	if s.publisher == nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		sseEvt, err := pendingBoardEventToSSEEvent(workspaceID, ev)
		if err != nil {
			continue
		}
		_ = s.publisher.Publish(ctx, sseEvt)
	}
}

// taskGraphPayload marshals a dependency/review event payload; invalid JSON cannot
// reach task_events because insertTaskEventTx redacts and falls back to '{}'.
func taskGraphPayload(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return raw
}
