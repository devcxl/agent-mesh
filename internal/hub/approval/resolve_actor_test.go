package approval_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func seedPendingApprovalForActorTest(t *testing.T, store *memStore, wsID, sessID uuid.UUID) string {
	t.Helper()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	ctx := approval.WithScope(context.Background(), db.Scope{DeviceID: newUUID(t), WorkspaceID: &wsID})
	created, err := newActorTestService(t, store).CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         uuid.NewString(),
		ExpectedGitTreeSha:   "tree-1",
		ExpectedFencingToken: 7,
		TtlSeconds:           600,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"echo hi"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch seed: %v", err)
	}
	return created.Msg.Approvals[0].Id
}

func newUUID(t *testing.T) *uuid.UUID {
	t.Helper()
	id := uuid.New()
	return &id
}

func newActorTestService(t *testing.T, store *memStore) *approval.Service {
	t.Helper()
	fixedNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store.mu.Lock()
	store.now = func() time.Time { return fixedNow }
	store.mu.Unlock()
	svc, err := approval.NewService(approval.ServiceConfig{
		Store: store,
		Now:   func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestResolveApprovalRejectsDeviceScope(t *testing.T) {
	store := newMemStore(nil)
	svc := newActorTestService(t, store)
	wsID, sessID := uuid.New(), uuid.New()
	approvalID := seedPendingApprovalForActorTest(t, store, wsID, sessID)
	devID := uuid.New()

	cases := []struct {
		name string
		ctx  context.Context
	}{
		{
			name: "device-only scope",
			ctx:  approval.WithScope(context.Background(), db.Scope{DeviceID: &devID, WorkspaceID: &wsID}),
		},
		{
			name: "mixed user and device scope",
			ctx: approval.WithScope(context.Background(), db.Scope{
				UserID: newUUID(t), DeviceID: &devID, WorkspaceID: &wsID,
			}),
		},
		{
			name: "device principal",
			ctx: auth.ContextWithPrincipal(context.Background(), auth.Principal{
				DeviceID:    &devID,
				WorkspaceID: &wsID,
				IsDevice:    true,
			}),
		},
		{
			name: "dual principal flagged as device",
			ctx: auth.ContextWithPrincipal(context.Background(), auth.Principal{
				UserID:      newUUID(t),
				DeviceID:    &devID,
				WorkspaceID: &wsID,
				UserRole:    "owner",
				IsUser:      true,
				IsDevice:    true,
			}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.ResolveApproval(tc.ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
				WorkspaceId: wsID.String(),
				ApprovalId:  approvalID,
				Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
			}))
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("ResolveApproval error = %v, want PermissionDenied", err)
			}
			store.mu.Lock()
			status := store.approvals[uuid.MustParse(approvalID)].status
			store.mu.Unlock()
			if status != "pending" {
				t.Fatalf("approval status = %q, want pending", status)
			}
		})
	}
}

func TestResolveApprovalAllowsWorkspaceUsersAndIdempotentReplay(t *testing.T) {
	store := newMemStore(nil)
	svc := newActorTestService(t, store)
	wsID, sessID := uuid.New(), uuid.New()
	userID := uuid.New()
	approvalID := seedPendingApprovalForActorTest(t, store, wsID, sessID)
	ctx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		UserID:      &userID,
		WorkspaceID: &wsID,
		UserRole:    "member",
		IsUser:      true,
	})

	req := &hubv1.ResolveApprovalRequest{
		WorkspaceId:    wsID.String(),
		ApprovalId:     approvalID,
		Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		DecisionNote:   "looks safe",
		IdempotencyKey: "actor-test-replay",
	}
	first, err := svc.ResolveApproval(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("ResolveApproval first: %v", err)
	}
	if !first.Msg.GetWonCas() || first.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("first resolve = %+v, want won_cas=true approved", first.Msg)
	}
	if first.Msg.GetApproval().GetDecidedByUserId() != userID.String() {
		t.Fatalf("decided_by_user_id = %q, want %s", first.Msg.GetApproval().GetDecidedByUserId(), userID)
	}

	replay, err := svc.ResolveApproval(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("ResolveApproval replay: %v", err)
	}
	if !replay.Msg.GetWonCas() || replay.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("replay = %+v, want identical approved response", replay.Msg)
	}
	if replay.Msg.GetApproval().GetId() != approvalID {
		t.Fatalf("replay approval id = %q, want %s", replay.Msg.GetApproval().GetId(), approvalID)
	}
}

func TestResolveApprovalRejectsNonDecidingUserRole(t *testing.T) {
	store := newMemStore(nil)
	svc := newActorTestService(t, store)
	wsID, sessID := uuid.New(), uuid.New()
	approvalID := seedPendingApprovalForActorTest(t, store, wsID, sessID)
	ctx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		UserID:      newUUID(t),
		WorkspaceID: &wsID,
		UserRole:    "viewer",
		IsUser:      true,
	})
	if _, err := svc.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: wsID.String(),
		ApprovalId:  approvalID,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer ResolveApproval error = %v, want PermissionDenied", err)
	}
}

func TestDeviceCanStillCreateAndReadApprovalsButNotResolve(t *testing.T) {
	store := newMemStore(nil)
	svc := newActorTestService(t, store)
	wsID, sessID := uuid.New(), uuid.New()
	devID := uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	devCtx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		DeviceID:    &devID,
		WorkspaceID: &wsID,
		IsDevice:    true,
	})

	created, err := svc.CreateApprovalBatch(devCtx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         uuid.NewString(),
		ExpectedGitTreeSha:   "tree-2",
		ExpectedFencingToken: 7,
		TtlSeconds:           600,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"echo hi"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("device CreateApprovalBatch: %v", err)
	}
	approvalID := created.Msg.Approvals[0].Id

	got, err := svc.GetApproval(devCtx, connect.NewRequest(&hubv1.GetApprovalRequest{
		WorkspaceId: protoString(wsID.String()),
		ApprovalId:  approvalID,
	}))
	if err != nil {
		t.Fatalf("device GetApproval: %v", err)
	}
	if got.Msg.GetApproval().GetId() != approvalID {
		t.Fatalf("GetApproval id = %q, want %s", got.Msg.GetApproval().GetId(), approvalID)
	}

	if _, err := svc.ResolveApproval(devCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: wsID.String(),
		ApprovalId:  approvalID,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("device ResolveApproval error = %v, want PermissionDenied", err)
	}
}
