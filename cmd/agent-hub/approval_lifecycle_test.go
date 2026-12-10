package main

import (
	"context"
	"testing"
	"time"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/protocol"
	"github.com/google/uuid"
)

// TestApprovalLifecyclePublisherPublishesApprovalRequired pins P1-13: a new
// approval batch must emit ApprovalRequired and a WAITING_APPROVAL status
// transition on the session SSE topic.
func TestApprovalLifecyclePublisherPublishesApprovalRequired(t *testing.T) {
	broker := gateway.NewBroker(gateway.BrokerConfig{})
	pub := &approvalLifecyclePublisher{broker: broker}

	wsID, sessionID := uuid.New(), uuid.New()
	sub, err := broker.Subscribe(protocol.SessionTopic(sessionID.String()), "")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	if err := pub.PublishApprovalBatch(context.Background(), approval.ApprovalBatchEvent{
		WorkspaceID:     wsID,
		SessionID:       sessionID,
		ApprovalBatchID: uuid.New(),
		Approvals:       []*hubv1.ToolApproval{{Id: uuid.NewString()}},
	}); err != nil {
		t.Fatalf("PublishApprovalBatch: %v", err)
	}

	var sawApprovalRequired, sawWaiting bool
	deadline := time.After(2 * time.Second)
	for !(sawApprovalRequired && sawWaiting) {
		select {
		case msg := <-sub.C:
			if msg.SessionEvent.GetApprovalRequired() != nil {
				sawApprovalRequired = true
			}
			if ev := msg.SessionEvent.GetStatusChanged(); ev != nil &&
				ev.GetNewStatus() == hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL {
				sawWaiting = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE events (approval_required=%v waiting=%v)", sawApprovalRequired, sawWaiting)
		}
	}

	if err := pub.PublishSessionStatus(context.Background(), wsID, sessionID, "waiting_approval", "active", "approval_expired"); err != nil {
		t.Fatalf("PublishSessionStatus: %v", err)
	}
	select {
	case msg := <-sub.C:
		ev := msg.SessionEvent.GetStatusChanged()
		if ev == nil || ev.GetNewStatus() != hubv1.SessionStatus_SESSION_STATUS_ACTIVE || ev.GetReason() != "approval_expired" {
			t.Fatalf("status event = %+v, want active approval_expired", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session status event")
	}
}
