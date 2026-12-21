package approval_test

import (
	"context"
	"github.com/devcxl/agent-mesh/internal/testhub"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func strPtr(v string) *string { return &v }

func TestGetApprovalNOBYPASSRLSIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()

	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}
	daveWsB := auth.WithScope(ctx, db.Scope{UserID: &f.DaveID, WorkspaceID: &f.WsBID})
	aliceWsA := auth.WithScope(ctx, db.Scope{UserID: &f.AliceID, WorkspaceID: &f.WsAID})
	aliceNoWS := auth.WithScope(ctx, db.Scope{UserID: &f.AliceID})

	// A single approval read requires an explicit/resolved workspace.
	if _, err := svc.GetApproval(aliceNoWS, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId: f.AppBID.String(),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument without workspace, got %v", err)
	}

	// Cross-workspace read is hidden by RLS and mapped to NotFound.
	if _, err := svc.GetApproval(aliceWsA, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  f.AppBID.String(),
		WorkspaceId: strPtr(f.WsAID.String()),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expected NotFound for cross-workspace approval, got %v", err)
	}

	// Seed a secret in the persisted snapshot to prove read-time redaction.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE tool_approvals
			SET arguments_snapshot = '{"api_key":"sk-ant-api03-abcdefghijklmnop123456"}'
			WHERE id = $1`, f.AppBID)
		return err
	}); err != nil {
		t.Fatalf("seed secret arguments: %v", err)
	}

	resp, err := svc.GetApproval(daveWsB, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  f.AppBID.String(),
		WorkspaceId: strPtr(f.WsBID.String()),
	}))
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	got := resp.Msg.GetApproval()
	if got.GetId() != f.AppBID.String() || got.GetSessionId() != f.SessBID.String() {
		t.Fatalf("unexpected approval identity: %+v", got)
	}
	if got.GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING {
		t.Fatalf("status = %v, want pending", got.GetStatus())
	}
	if strings.Contains(got.GetArgumentsSnapshotJson(), "sk-ant-api03") || !strings.Contains(got.GetArgumentsSnapshotJson(), "[REDACTED]") {
		t.Fatalf("arguments not redacted: %s", got.GetArgumentsSnapshotJson())
	}
	if resp.Msg.GetBatchPendingCount() != 1 || resp.Msg.GetBatchTotalCount() != 1 {
		t.Fatalf("batch counts = %d/%d, want 1/1", resp.Msg.GetBatchPendingCount(), resp.Msg.GetBatchTotalCount())
	}

	// Resolve out-of-band, then read the decision back (the node wait path).
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE tool_approvals
			SET status = 'modified_approved',
			    modified_arguments = '{"command":"echo b"}',
			    decided_by_user_id = $2,
			    decided_by_device_id = $3,
			    decided_at = now()
			WHERE id = $1`, f.AppBID, f.AliceID, f.ExecDevID)
		return err
	}); err != nil {
		t.Fatalf("resolve out-of-band: %v", err)
	}

	resp, err = svc.GetApproval(daveWsB, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  f.AppBID.String(),
		WorkspaceId: strPtr(f.WsBID.String()),
	}))
	if err != nil {
		t.Fatalf("GetApproval after resolve: %v", err)
	}
	got = resp.Msg.GetApproval()
	if got.GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED {
		t.Fatalf("status = %v, want modified_approved", got.GetStatus())
	}
	if got.GetDecision() != hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED {
		t.Fatalf("decision = %v, want modified_approved", got.GetDecision())
	}
	if got.GetModifiedArgumentsJson() == "" || got.GetDecidedAt() == nil {
		t.Fatalf("missing modified arguments/decided_at: %+v", got)
	}
	if got.GetDecidedByUserId() != f.AliceID.String() || got.GetDecidedByDeviceId() != f.ExecDevID.String() {
		t.Fatalf("unexpected decider: %+v", got)
	}
	if resp.Msg.GetBatchPendingCount() != 0 || resp.Msg.GetBatchTotalCount() != 1 {
		t.Fatalf("batch counts after resolve = %d/%d, want 0/1", resp.Msg.GetBatchPendingCount(), resp.Msg.GetBatchTotalCount())
	}

	// Batch counts and task_id come from sibling approvals on the same batch.
	batchID := uuid.New()
	extraID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name,
				arguments_snapshot, status, approval_batch_id, expires_at, created_at
			) VALUES
				($1, $3, $4, $5, 'bash', '{"command":"ls"}', 'pending', $6, now() + interval '15 minutes', now() - interval '1 minute'),
				($2, $3, $4, $7, 'bash', '{"command":"pwd"}', 'pending', $6, now() + interval '15 minutes', now() - interval '2 minutes')`,
			extraID, uuid.New(), f.WsAID, f.SessAID, f.BlkA1, batchID, f.BlkA2)
		return err
	}); err != nil {
		t.Fatalf("seed batched approvals: %v", err)
	}

	batchResp, err := svc.GetApproval(aliceWsA, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  extraID.String(),
		WorkspaceId: strPtr(f.WsAID.String()),
	}))
	if err != nil {
		t.Fatalf("GetApproval batched: %v", err)
	}
	if got := batchResp.Msg.GetApproval(); got.GetTaskId() != f.TaskAID.String() {
		t.Fatalf("task_id = %q, want %q", got.GetTaskId(), f.TaskAID)
	}
	if batchResp.Msg.GetBatchPendingCount() != 2 || batchResp.Msg.GetBatchTotalCount() != 2 {
		t.Fatalf("batch counts = %d/%d, want 2/2", batchResp.Msg.GetBatchPendingCount(), batchResp.Msg.GetBatchTotalCount())
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE tool_approvals SET status = 'approved', decided_at = now() WHERE id = $1`, extraID)
		return err
	}); err != nil {
		t.Fatalf("approve batched: %v", err)
	}
	batchResp, err = svc.GetApproval(aliceWsA, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  extraID.String(),
		WorkspaceId: strPtr(f.WsAID.String()),
	}))
	if err != nil {
		t.Fatalf("GetApproval batched after approve: %v", err)
	}
	if batchResp.Msg.GetBatchPendingCount() != 1 || batchResp.Msg.GetBatchTotalCount() != 2 {
		t.Fatalf("batch counts after approve = %d/%d, want 1/2", batchResp.Msg.GetBatchPendingCount(), batchResp.Msg.GetBatchTotalCount())
	}

	// Unknown approval maps to NotFound.
	if _, err := svc.GetApproval(daveWsB, connect.NewRequest(&hubv1.GetApprovalRequest{
		ApprovalId:  "99999999-9999-4999-8999-999999999999",
		WorkspaceId: strPtr(f.WsBID.String()),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expected NotFound for unknown approval, got %v", err)
	}
}
