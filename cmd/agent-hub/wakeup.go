package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// sessionWakeupPublisher bridges approval batch wakeups onto the session SSE topic so
// HTTP SSE subscribers observe the resolution (orchestrators can then resume the run).
//
// The session SSE topic is deliberately reused instead of adding a new gateway publish
// path: Broker.Publish already owns replay-buffer ordering, cursor assignment, and
// per-topic limit enforcement. Two events go out, because the two transports differ:
//   - delta "approval_resolved" carries the batch payload for HTTP SSE subscribers.
//   - status_changed resumes Connect SubscribeSessionStream clients, whose oneof has no
//     approval payload, mirroring the waiting_approval -> active transition performed by
//     the approval transaction.
type sessionWakeupPublisher struct {
	broker *gateway.Broker
}

var _ approval.BatchWakeupPublisher = (*sessionWakeupPublisher)(nil)

// approvalResolvedEvent is the JSON payload published on session/{id} with kind=delta.
type approvalResolvedEvent struct {
	Type            string            `json:"type"`
	WorkspaceID     string            `json:"workspace_id"`
	SessionID       string            `json:"session_id"`
	ApprovalBatchID string            `json:"approval_batch_id,omitempty"`
	TaskID          string            `json:"task_id,omitempty"`
	CheckpointID    string            `json:"checkpoint_id,omitempty"`
	ExpectedTreeSHA string            `json:"expected_git_tree_sha,omitempty"`
	FencingToken    *int64            `json:"fencing_token,omitempty"`
	Approvals       []json.RawMessage `json:"approvals,omitempty"`
	ResolvedAt      string            `json:"resolved_at"`
}

// PublishBatchWakeup publishes a single approval_resolved delta to session/{session_id}.
func (p *sessionWakeupPublisher) PublishBatchWakeup(ctx context.Context, ev approval.BatchWakeupEvent) error {
	if p == nil || p.broker == nil {
		return nil
	}
	if ev.SessionID == uuid.Nil {
		return fmt.Errorf("publish batch wakeup: missing session id for batch %s", ev.ApprovalBatchID)
	}

	approvals := make([]json.RawMessage, 0, len(ev.Approvals))
	for _, item := range ev.Approvals {
		if item == nil {
			continue
		}
		raw, err := protojson.Marshal(item)
		if err != nil {
			return fmt.Errorf("marshal approval %s: %w", item.GetId(), err)
		}
		approvals = append(approvals, raw)
	}

	payload, err := json.Marshal(approvalResolvedEvent{
		Type:            "approval_resolved",
		WorkspaceID:     ev.WorkspaceID.String(),
		SessionID:       ev.SessionID.String(),
		ApprovalBatchID: ev.ApprovalBatchID.String(),
		TaskID:          uuidPtrString(ev.TaskID),
		CheckpointID:    uuidPtrString(ev.CheckpointID),
		ExpectedTreeSHA: ev.ExpectedTreeSHA,
		FencingToken:    ev.FencingToken,
		Approvals:       approvals,
		ResolvedAt:      ev.ResolvedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("marshal approval_resolved payload: %w", err)
	}

	if _, err := p.broker.Publish(
		protocol.SessionTopic(ev.SessionID.String()),
		protocol.SSEKindDelta,
		payload,
		nil,
	); err != nil {
		return fmt.Errorf("publish approval_resolved for session %s: %w", ev.SessionID, err)
	}

	// Connect stream subscribers cannot parse approval_resolved, so resume them with the
	// status transition the approval transaction already committed.
	if _, err := p.broker.PublishSessionStatus(ev.SessionID.String(), &hubv1.SessionStatusEvent{
		PreviousStatus: hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL,
		NewStatus:      hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
		Reason:         "approval_batch_resolved",
	}); err != nil {
		return fmt.Errorf("publish session resume status for session %s: %w", ev.SessionID, err)
	}
	return nil
}

// uuidPtrString renders an optional UUID as a string, empty when nil.
func uuidPtrString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}
