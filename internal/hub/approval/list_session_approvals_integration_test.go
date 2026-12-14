package approval_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
)

func TestListSessionApprovalsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedPGFixtures(t, sysPool)
	ctx := context.Background()

	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}
	aliceWsA := approval.WithScope(ctx, db.Scope{UserID: &f.aliceID, WorkspaceID: &f.wsAID})
	daveWsB := approval.WithScope(ctx, db.Scope{UserID: &f.daveID, WorkspaceID: &f.wsBID})

	batchID := uuid.New()
	appr1, appr2 := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE sessions SET status = 'waiting_approval', execution_fencing_token = 9 WHERE id = $1`,
			f.sessAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name,
				arguments_snapshot, status, modified_arguments, decision_note,
				approval_batch_id, expected_fencing_token, expected_git_tree_sha, checkpoint_id,
				expires_at, created_at
			) VALUES
				($1, $3, $4, $5, 'bash', '{"command":"echo secret","api_key":"sk-ant-api03-abcdefghijklmnop123456"}',
				 'pending', NULL, NULL, $7, 9, 'tree-1', $8, now() + interval '15 minutes', now() - interval '1 minute'),
				($2, $3, $4, $6, 'write_file', '{"path":"a.txt","content":"b"}',
				 'approved', NULL, 'ok', $7, 9, 'tree-1', $8, now() + interval '15 minutes', now())`,
			appr1, appr2, f.wsAID, f.sessAID, f.blkA1, f.blkA2, batchID, f.cpAID)
		return err
	}); err != nil {
		t.Fatalf("seed session approvals: %v", err)
	}

	resp, err := svc.ListSessionApprovals(aliceWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.wsAID.String(),
		SessionId:   f.sessAID.String(),
	}))
	if err != nil {
		t.Fatalf("ListSessionApprovals: %v", err)
	}
	if resp.Msg.GetSessionStatus() != "waiting_approval" {
		t.Fatalf("session status = %q, want waiting_approval", resp.Msg.GetSessionStatus())
	}
	if resp.Msg.GetSessionExecutionFencingToken() != 9 {
		t.Fatalf("session fencing token = %d, want 9", resp.Msg.GetSessionExecutionFencingToken())
	}
	got := resp.Msg.GetApprovals()
	if len(got) != 2 {
		t.Fatalf("approvals = %d, want 2", len(got))
	}
	if got[0].GetId() != appr2.String() || got[1].GetId() != appr1.String() {
		t.Fatalf("ordering = %s,%s, want newest first %s,%s",
			got[0].GetId(), got[1].GetId(), appr2, appr1)
	}
	if got[0].GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED ||
		got[0].GetDecision() != hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED {
		t.Fatalf("approved row = %+v", got[0])
	}
	if got[1].GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING {
		t.Fatalf("pending row status = %s", got[1].GetStatus())
	}
	if strings.Contains(got[1].GetArgumentsSnapshotJson(), "sk-ant-api03") ||
		!strings.Contains(got[1].GetArgumentsSnapshotJson(), "[REDACTED]") {
		t.Fatalf("arguments not redacted: %s", got[1].GetArgumentsSnapshotJson())
	}
	if got[0].GetApprovalBatchId() != batchID.String() || got[0].GetExpectedFencingToken() != 9 {
		t.Fatalf("batch/fencing metadata = %q/%d", got[0].GetApprovalBatchId(), got[0].GetExpectedFencingToken())
	}

	filtered, err := svc.ListSessionApprovals(aliceWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId:     f.wsAID.String(),
		SessionId:       f.sessAID.String(),
		ApprovalBatchId: strPtr(batchID.String()),
	}))
	if err != nil {
		t.Fatalf("ListSessionApprovals(batch): %v", err)
	}
	if len(filtered.Msg.GetApprovals()) != 2 {
		t.Fatalf("batch filtered approvals = %d, want 2", len(filtered.Msg.GetApprovals()))
	}

	// Cross-workspace access fails closed.
	if _, err := svc.ListSessionApprovals(daveWsB, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.wsBID.String(),
		SessionId:   f.sessAID.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-workspace error = %v, want NotFound", err)
	}
	if _, err := svc.ListSessionApprovals(aliceWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.wsAID.String(),
		SessionId:   uuid.NewString(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown session error = %v, want NotFound", err)
	}
	if _, err := svc.ListSessionApprovals(aliceWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.wsAID.String(),
		SessionId:   "not-a-uuid",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid session error = %v, want InvalidArgument", err)
	}
}
