package approval_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/testhub"
)

// TestMixedModifiedApprovalBatchRebindsOnlyModifiedClaimIntegration resolves a
// multi-item batch with one MODIFIED_APPROVED item and one APPROVED item. The
// modified item's authorized claim must rebind to the modified-arguments
// fingerprint; its sibling's claim must stay bound to the original snapshot.
// Claims using the wrong (old/cross-item) fingerprint must be rejected without
// mutating either row, and both effective fingerprints must claim once after the
// execution epoch advances.
func TestMixedModifiedApprovalBatchRebindsOnlyModifiedClaimIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	userScope := auth.WithScope(ctx, db.Scope{UserID: &f.AliceID, WorkspaceID: &f.WsAID})

	var msgID uuid.UUID
	if err := sysPool.QueryRow(ctx, `SELECT message_id FROM message_blocks WHERE id=$1`, f.BlkA1).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	wtID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, status)
			VALUES ($1,$2,$3,$4,$5,'agent/mixed','main',repeat('d',40),'active')`,
			wtID, f.WsAID, f.ExecDevID, "mixed-wt-"+wtID.String(), "/tmp/mixed-"+wtID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sessions
			SET device_id=$2, status='active', execution_fencing_token=7,
			    worktree_id=$3, execution_deadline_at=clock_timestamp() + interval '15 minutes',
			    execution_started_at=COALESCE(execution_started_at, clock_timestamp()),
			    head_message_id=$4
			WHERE id=$1`,
			f.SessAID, f.ExecDevID, wtID, msgID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE worktrees
			SET status='active', device_id=$2, lease_session_id=$1, lease_device_id=$2,
			    lease_expires_at=clock_timestamp() + interval '15 minutes', fencing_token=7
			WHERE id=$3 AND workspace_id=$4`,
			f.SessAID, f.ExecDevID, wtID, f.WsAID)
		return err
	}); err != nil {
		t.Fatalf("prepare mixed batch session: %v", err)
	}

	created, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(),
		CheckpointId: f.CpAID.String(), ExpectedGitTreeSha: "abc123tree", ExpectedFencingToken: 7,
		ExecutionClaimProtocolVersion: approval.ExecutionClaimProtocolVersion,
		Items: []*hubv1.ApprovalItemInput{
			{
				MessageBlockId: f.BlkA1.String(), ToolId: f.ToolAID.String(), ToolName: "bash",
				ArgumentsSnapshotJson: `{"command":"echo sk-ant-api03-secretvalue1234567890"}`,
			},
			{
				MessageBlockId: f.BlkA2.String(), ToolId: f.ToolAID.String(), ToolName: "bash",
				ArgumentsSnapshotJson: `{"command":"git status"}`,
			},
		},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch mixed: %v", err)
	}
	if len(created.Msg.GetApprovals()) != 2 {
		t.Fatalf("approvals = %d, want 2", len(created.Msg.GetApprovals()))
	}
	approvalByBlock := map[uuid.UUID]uuid.UUID{}
	for _, a := range created.Msg.GetApprovals() {
		id, _ := uuid.Parse(a.GetId())
		blockID, _ := uuid.Parse(a.GetMessageBlockId())
		approvalByBlock[blockID] = id
	}
	modifiedApproval := approvalByBlock[f.BlkA1]
	siblingApproval := approvalByBlock[f.BlkA2]
	if modifiedApproval == uuid.Nil || siblingApproval == uuid.Nil {
		t.Fatalf("approval mapping incomplete: %+v", approvalByBlock)
	}

	_, modifiedOriginalFP := queryClaimFingerprint(t, sysPool, modifiedApproval)
	_, siblingOriginalFP := queryClaimFingerprint(t, sysPool, siblingApproval)
	if modifiedOriginalFP == siblingOriginalFP {
		t.Fatal("fixture fingerprints unexpectedly equal")
	}
	modifiedFP := mustFingerprint(t, `{"command":"git status -s"}`)

	resolved, err := svc.ResolveApproval(userScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: modifiedApproval.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status -s"}`,
		IdempotencyKey:        "mixed-modify-" + modifiedApproval.String(),
	}))
	if err != nil || !resolved.Msg.GetWonCas() {
		t.Fatalf("ResolveApproval modified = %+v err=%v", resolved, err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, modifiedApproval); status != "authorized" || fp != modifiedFP {
		t.Fatalf("modified claim = %q/%s, want authorized/%s", status, fp, modifiedFP)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, siblingApproval); status != "authorized" || fp != siblingOriginalFP {
		t.Fatalf("sibling claim changed after modified resolve: %q/%s, want authorized/%s", status, fp, siblingOriginalFP)
	}

	approved, err := svc.ResolveApproval(userScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: siblingApproval.String(),
		Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		IdempotencyKey: "mixed-approve-" + siblingApproval.String(),
	}))
	if err != nil || !approved.Msg.GetWonCas() {
		t.Fatalf("ResolveApproval approved = %+v err=%v", approved, err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, siblingApproval); status != "authorized" || fp != siblingOriginalFP {
		t.Fatalf("approved sibling claim = %q/%s, want authorized/%s", status, fp, siblingOriginalFP)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, modifiedApproval); status != "authorized" || fp != modifiedFP {
		t.Fatalf("modified claim changed after sibling resolve: %q/%s, want authorized/%s", status, fp, modifiedFP)
	}

	// Node re-acquires the next execution epoch after the approval pause.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token=8 WHERE id=$1`, f.SessAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE worktrees SET fencing_token=8 WHERE id=$1 AND workspace_id=$2`, wtID, f.WsAID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	claim := func(approvalID, blockID uuid.UUID, callID, fp string) error {
		_, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
			ArgumentsFingerprint: fp, FencingToken: 8,
		}))
		return err
	}

	if err := claim(modifiedApproval, f.BlkA1, "call-a1", modifiedOriginalFP); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("modified approval original fingerprint error = %v, want FailedPrecondition", err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, modifiedApproval); status != "authorized" || fp != modifiedFP {
		t.Fatalf("rejected old-fingerprint claim mutated modified row: %q/%s", status, fp)
	}
	if err := claim(siblingApproval, f.BlkA2, "call-a2", modifiedFP); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("sibling approval cross-item fingerprint error = %v, want FailedPrecondition", err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, siblingApproval); status != "authorized" || fp != siblingOriginalFP {
		t.Fatalf("rejected cross-item claim mutated sibling row: %q/%s", status, fp)
	}
	if err := claim(modifiedApproval, f.BlkA1, "call-a1", modifiedFP); err != nil {
		t.Fatalf("modified approval effective claim: %v", err)
	}
	if err := claim(siblingApproval, f.BlkA2, "call-a2", siblingOriginalFP); err != nil {
		t.Fatalf("approved sibling effective claim: %v", err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, modifiedApproval); status != "claimed" || fp != modifiedFP {
		t.Fatalf("modified claim after claim = %q/%s, want claimed/%s", status, fp, modifiedFP)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, siblingApproval); status != "claimed" || fp != siblingOriginalFP {
		t.Fatalf("sibling claim after claim = %q/%s, want claimed/%s", status, fp, siblingOriginalFP)
	}
}
