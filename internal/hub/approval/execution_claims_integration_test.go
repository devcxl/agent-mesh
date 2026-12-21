package approval_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/devcxl/agent-mesh/internal/testhub"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type claimApprovalSeed struct {
	args          string
	modifiedArgs  string
	status        string
	callID        string
	fencing       int64
	checkpointID  *uuid.UUID
	treeSHA       *string
	expectedFence *int64
	// noClaim simulates a legacy/pre-cutover approval without any claim row.
	noClaim bool
	// claimStatus overrides the seeded claim status (default authorized).
	claimStatus string
}

func seedClaimApproval(t *testing.T, sysPool *pgxpool.Pool, f testhub.ApprovalFixtures, opts claimApprovalSeed) (approvalID, blockID uuid.UUID, fingerprint string) {
	t.Helper()
	if opts.args == "" {
		opts.args = `{"command":"git status"}`
	}
	if opts.status == "" {
		opts.status = "approved"
	}
	if opts.fencing == 0 {
		opts.fencing = 7
	}
	if opts.callID == "" {
		opts.callID = "claim-" + uuid.NewString()
	}
	approvalID, blockID = uuid.New(), uuid.New()
	msgID := uuid.New()
	if opts.checkpointID == nil && opts.treeSHA == nil && opts.expectedFence == nil {
		cp := f.CpAID
		tree := "abc123tree"
		fence := int64(5)
		opts.checkpointID, opts.treeSHA, opts.expectedFence = &cp, &tree, &fence
	}
	ctx := context.Background()
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var existingWorktree *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT worktree_id FROM sessions WHERE id = $1`, f.SessAID).Scan(&existingWorktree); err != nil {
			return err
		}
		if existingWorktree == nil {
			wtID := uuid.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, status)
				VALUES ($1,$2,$3,$4,$5,'agent/claim','main',repeat('a',40),'active')`,
				wtID, f.WsAID, f.ExecDevID, "claim-wt-"+wtID.String(), "/tmp/claim-"+wtID.String()); err != nil {
				return err
			}
			existingWorktree = &wtID
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sessions
			SET device_id = $2, status = 'active', execution_fencing_token = $3,
			    worktree_id = $4, execution_deadline_at = clock_timestamp() + interval '15 minutes',
			    execution_started_at = COALESCE(execution_started_at, clock_timestamp())
			WHERE id = $1`,
			f.SessAID, f.ExecDevID, opts.fencing, *existingWorktree); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE worktrees
			SET status = 'active', device_id = $2, lease_session_id = $1, lease_device_id = $2,
			    lease_expires_at = clock_timestamp() + interval '15 minutes', fencing_token = $3
			WHERE id = $4 AND workspace_id = $5`,
			f.SessAID, f.ExecDevID, opts.fencing, *existingWorktree, f.WsAID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`,
			msgID, f.SessAID, f.WsAID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, f.SessAID, msgID); err != nil {
			return err
		}
		payload := fmt.Sprintf(`{"tool_name":"bash","arguments":%s}`, opts.args)
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			VALUES ($1,$2,$3,$4,0,'tool_use',$5,$6::jsonb)`,
			blockID, msgID, f.SessAID, f.WsAID, opts.callID, payload); err != nil {
			return err
		}
		var modified any
		if opts.modifiedArgs != "" {
			modified = opts.modifiedArgs
		}
		batchID := uuid.New()
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name,
				arguments_snapshot, status, modified_arguments,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at
			) VALUES ($1,$2,$3,$4,'bash',$5::jsonb,$6,$7::jsonb,$8,$9,$10,$11, now() + interval '15 minutes')`,
			approvalID, f.WsAID, f.SessAID, blockID, opts.args, opts.status, modified,
			opts.checkpointID, opts.treeSHA, opts.expectedFence, batchID)
		if err != nil {
			return err
		}
		if !opts.noClaim {
			claimStatus := opts.claimStatus
			if claimStatus == "" {
				claimStatus = "authorized"
			}
			// CreateApprovalBatch(v1) always binds the authorized claim row to the
			// original arguments snapshot; MODIFIED_APPROVED rebinds it later in
			// ResolveApproval. Hand-seeded fixtures follow the same rule so they
			// cannot mask a missing rebind.
			claimFP, fpErr := protocol.RedactedJSONFingerprint([]byte(opts.args))
			if fpErr != nil {
				return fpErr
			}
			var result any
			if claimStatus == "completed" {
				result = `{"content":"prior","truncated":false,"is_error":false,"metadata_json":""}`
			}
			if claimStatus == "completed" {
				_, err = tx.Exec(ctx, `
					INSERT INTO approval_execution_claims (
						approval_id, workspace_id, session_id, device_id, message_block_id,
						tool_call_id, tool_name, arguments_fingerprint, status, result, completed_at
					) VALUES ($1,$2,$3,$4,$5,$6,'bash',$7,'completed',$8::jsonb, now())`,
					approvalID, f.WsAID, f.SessAID, f.ExecDevID, blockID, opts.callID, claimFP, result)
			} else {
				_, err = tx.Exec(ctx, `
					INSERT INTO approval_execution_claims (
						approval_id, workspace_id, session_id, device_id, message_block_id,
						tool_call_id, tool_name, arguments_fingerprint, status
					) VALUES ($1,$2,$3,$4,$5,$6,'bash',$7,$8)`,
					approvalID, f.WsAID, f.SessAID, f.ExecDevID, blockID, opts.callID, claimFP, claimStatus)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed claim approval: %v", err)
	}
	effective := opts.args
	if opts.status == "modified_approved" {
		effective = opts.modifiedArgs
	}
	fp, err := protocol.RedactedJSONFingerprint([]byte(effective))
	if err != nil {
		t.Fatal(err)
	}
	return approvalID, blockID, fp
}

func newExtraExecDevice(t *testing.T, sysPool *pgxpool.Pool, wsID uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ctx := context.Background()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id, status)
			VALUES ($1, $2, 'extra-exec', 'server_node', NULL, 'online')`,
			id, "extra-exec-"+id.String()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1, $2, 'execute')`, id, wsID)
		return err
	}); err != nil {
		t.Fatalf("insert extra exec device: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, id)
			return nil
		})
	})
	return id
}

func TestApprovalExecutionClaimLifecycleIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	roScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.RoDevID, WorkspaceID: &f.WsAID})

	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	baseClaim := func(fingerprint, callID string) *connect.Request[hubv1.ClaimApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId:          f.WsAID.String(),
			SessionId:            f.SessAID.String(),
			ApprovalId:           approvalID.String(),
			MessageBlockId:       blockID.String(),
			ToolCallId:           callID,
			ToolName:             "bash",
			ArgumentsFingerprint: fingerprint,
			FencingToken:         7,
		})
	}
	// Find the seeded call id.
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}

	// Get before any execution claim reports the batch-creation authorized row.
	getResp, err := svc.GetApprovalExecution(execScope, connect.NewRequest(&hubv1.GetApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(), FencingToken: 7,
	}))
	if err != nil || !getResp.Msg.GetFound() ||
		getResp.Msg.GetExecution().GetStatus() != hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_AUTHORIZED {
		t.Fatalf("Get before claim = %+v err=%v, want authorized row", getResp, err)
	}

	// Conflicting identity/fingerprint requests are rejected before creating a claim.
	if _, err := svc.ClaimApprovalExecution(execScope, baseClaim("deadbeef", callID)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("malformed fingerprint error = %v, want InvalidArgument", err)
	}
	wrongFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"rm -rf /"}`))
	if _, err := svc.ClaimApprovalExecution(execScope, baseClaim(wrongFP, callID)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("wrong fingerprint error = %v, want FailedPrecondition", err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, baseClaim(fp, "wrong-call")); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("wrong tool_call_id error = %v, want FailedPrecondition", err)
	}

	created, err := svc.ClaimApprovalExecution(execScope, baseClaim(fp, callID))
	if err != nil {
		t.Fatalf("ClaimApprovalExecution: %v", err)
	}
	if created.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED {
		t.Fatalf("claim state = %v, want CREATED", created.Msg.GetState())
	}
	if ex := created.Msg.GetExecution(); ex.GetStatus() != hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED ||
		ex.GetApprovalId() != approvalID.String() || ex.GetMessageBlockId() != blockID.String() ||
		ex.GetToolCallId() != callID || ex.GetToolName() != "bash" || ex.GetArgumentsFingerprint() != fp {
		t.Fatalf("created execution = %+v", ex)
	}

	// Duplicate identical claim is idempotent and reports in-flight.
	dup, err := svc.ClaimApprovalExecution(execScope, baseClaim(fp, callID))
	if err != nil || dup.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT {
		t.Fatalf("duplicate claim = %+v err=%v, want IN_FLIGHT", dup, err)
	}
	// Conflicting identity/arguments for the same approval are rejected.
	if _, err := svc.ClaimApprovalExecution(execScope, baseClaim(wrongFP, callID)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("conflicting claim error = %v, want FailedPrecondition rejection", err)
	}

	// Completion validates device/fencing before persisting.
	completeReq := func(fence int64, content string) *connect.Request[hubv1.CompleteApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.CompleteApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			FencingToken: fence, ResultContent: content, ResultFullOutput: content + "-full",
			ResultTruncated: true, ResultIsError: false, ResultMetadataJson: `{"k":"v"}`,
		})
	}
	if _, err := svc.CompleteApprovalExecution(execScope, completeReq(6, "bad")); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("complete stale fencing error = %v, want FailedPrecondition", err)
	}
	if _, err := svc.CompleteApprovalExecution(roScope, completeReq(7, "bad")); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("complete wrong device error = %v, want PermissionDenied", err)
	}
	completed, err := svc.CompleteApprovalExecution(execScope, completeReq(7, "result-1"))
	if err != nil {
		t.Fatalf("CompleteApprovalExecution: %v", err)
	}
	if ex := completed.Msg.GetExecution(); ex.GetStatus() != hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED ||
		ex.GetResultContent() != "result-1" || ex.GetResultFullOutput() != "result-1-full" ||
		!ex.GetResultTruncated() || ex.GetResultMetadataJson() != `{"k":"v"}` || ex.GetCompletedAt() == nil {
		t.Fatalf("completed execution = %+v", ex)
	}
	// Idempotent completion keeps the first result.
	replay, err := svc.CompleteApprovalExecution(execScope, completeReq(7, "result-2"))
	if err != nil || replay.Msg.GetExecution().GetResultContent() != "result-1" {
		t.Fatalf("complete replay = %+v err=%v, want original result", replay, err)
	}

	getAfter, err := svc.GetApprovalExecution(execScope, connect.NewRequest(&hubv1.GetApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(), FencingToken: 7,
	}))
	if err != nil || !getAfter.Msg.GetFound() ||
		getAfter.Msg.GetExecution().GetStatus() != hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED ||
		getAfter.Msg.GetExecution().GetResultContent() != "result-1" {
		t.Fatalf("Get after complete = %+v err=%v", getAfter, err)
	}

	// Claim after completion returns the persisted result for reconciliation;
	// a conflicting identity remains rejected.
	claimedAgain, err := svc.ClaimApprovalExecution(execScope, baseClaim(fp, callID))
	if err != nil || claimedAgain.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED ||
		claimedAgain.Msg.GetExecution().GetResultContent() != "result-1" {
		t.Fatalf("claim after complete = %+v err=%v, want COMPLETED result", claimedAgain, err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, baseClaim(wrongFP, callID)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("conflict after complete error = %v, want FailedPrecondition rejection", err)
	}
}

func TestApprovalExecutionClaimValidationIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	roScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.RoDevID, WorkspaceID: &f.WsAID})
	extraDev := newExtraExecDevice(t, sysPool, f.WsAID)
	extraScope := auth.WithScope(ctx, db.Scope{DeviceID: &extraDev, WorkspaceID: &f.WsAID})

	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	claim := func(fence int64, call string, fingerprint string) *connect.Request[hubv1.ClaimApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			MessageBlockId: blockID.String(), ToolCallId: call, ToolName: "bash",
			ArgumentsFingerprint: fingerprint, FencingToken: fence,
		})
	}
	if _, err := svc.ClaimApprovalExecution(roScope, claim(7, callID, fp)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("read_only device claim error = %v, want PermissionDenied", err)
	}
	if _, err := svc.ClaimApprovalExecution(extraScope, claim(7, callID, fp)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("other execute device claim error = %v, want PermissionDenied", err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: uuid.NewString(), ApprovalId: approvalID.String(),
		MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("wrong session claim error = %v, want NotFound", err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, claim(6, callID, fp)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale fencing claim error = %v, want FailedPrecondition", err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, claim(0, callID, fp)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("missing fencing claim error = %v, want FailedPrecondition", err)
	}

	// Pending approval cannot be claimed.
	pendingID, pendingBlock, _ := seedClaimApproval(t, sysPool, f, claimApprovalSeed{status: "pending"})
	var pendingCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, pendingBlock).Scan(&pendingCall)
	pendingFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status"}`))
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: pendingID.String(),
		MessageBlockId: pendingBlock.String(), ToolCallId: pendingCall, ToolName: "bash",
		ArgumentsFingerprint: pendingFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("pending approval claim error = %v, want FailedPrecondition", err)
	}

	// Legacy/unbound approval and epoch-equal approval are rejected fail-closed.
	unboundID, unboundBlock, _ := seedClaimApproval(t, sysPool, f, claimApprovalSeed{
		checkpointID: nil, treeSHA: nil, expectedFence: nil,
	})
	// seedClaimApproval fills defaults only when all three are nil; force NULLs via SQL.
	if _, err := sysPool.Exec(ctx, `UPDATE tool_approvals SET checkpoint_id=NULL, expected_git_tree_sha=NULL, expected_fencing_token=NULL WHERE id=$1`, unboundID); err != nil {
		t.Fatal(err)
	}
	var unboundCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, unboundBlock).Scan(&unboundCall)
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: unboundID.String(),
		MessageBlockId: unboundBlock.String(), ToolCallId: unboundCall, ToolName: "bash",
		ArgumentsFingerprint: pendingFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unbound legacy approval claim error = %v, want FailedPrecondition", err)
	}
	sameEpochID, sameEpochBlock, sameEpochFP := seedClaimApproval(t, sysPool, f, claimApprovalSeed{fencing: 7, expectedFence: ptr64(7)})
	var sameEpochCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, sameEpochBlock).Scan(&sameEpochCall)
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: sameEpochID.String(),
		MessageBlockId: sameEpochBlock.String(), ToolCallId: sameEpochCall, ToolName: "bash",
		ArgumentsFingerprint: sameEpochFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("epoch-equal claim error = %v, want FailedPrecondition", err)
	}

	// Modified-approved effective arguments are fingerprinted, while the block
	// remains bound to the original approval snapshot. Follow the real service
	// flow: pending approval + authorized claim bound to the original args,
	// then ResolveApproval(MODIFIED_APPROVED) rebinds the claim.
	modID, modBlock, _ := seedClaimApproval(t, sysPool, f, claimApprovalSeed{status: "pending"})
	var modCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, modBlock).Scan(&modCall)
	originalFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status"}`))
	modFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status -s"}`))
	if status, fp := queryClaimFingerprint(t, sysPool, modID); status != "authorized" || fp != originalFP {
		t.Fatalf("pre-resolve claim = %q/%s, want authorized/%s", status, fp, originalFP)
	}
	modResolveScope := auth.WithScope(ctx, db.Scope{UserID: &f.AliceID, WorkspaceID: &f.WsAID})
	resolved, err := svc.ResolveApproval(modResolveScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: modID.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status -s"}`,
		IdempotencyKey:        "modified-claim-" + modID.String(),
	}))
	if err != nil || !resolved.Msg.GetWonCas() {
		t.Fatalf("ResolveApproval modified = %+v err=%v", resolved, err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, modID); status != "authorized" || fp != modFP {
		t.Fatalf("post-resolve claim = %q/%s, want authorized/%s", status, fp, modFP)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: modID.String(),
		MessageBlockId: modBlock.String(), ToolCallId: modCall, ToolName: "bash",
		ArgumentsFingerprint: originalFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("modified approval old fingerprint error = %v, want FailedPrecondition", err)
	}
	if resp, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: modID.String(),
		MessageBlockId: modBlock.String(), ToolCallId: modCall, ToolName: "bash",
		ArgumentsFingerprint: modFP, FencingToken: 7,
	})); err != nil || resp.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED {
		t.Fatalf("modified approval claim = %+v err=%v, want CREATED", resp, err)
	}

	// Mutating the persisted block payload after approval creation is rejected.
	mutBlockID, mutBlock, mutFP := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	var mutCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, mutBlock).Scan(&mutCall)
	if _, err := sysPool.Exec(ctx, `UPDATE message_blocks SET payload='{"tool_name":"bash","arguments":{"command":"git status --short"}}'::jsonb WHERE id=$1`, mutBlock); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: mutBlockID.String(),
		MessageBlockId: mutBlock.String(), ToolCallId: mutCall, ToolName: "bash",
		ArgumentsFingerprint: mutFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("mutated block payload claim error = %v, want FailedPrecondition", err)
	}
}

func ptr64(v int64) *int64 { return &v }

func TestCreateApprovalBatchRequiresBindingsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	base := func(cp, tree string, fence int64) *hubv1.CreateApprovalBatchRequest {
		return &hubv1.CreateApprovalBatchRequest{
			WorkspaceId:          f.WsAID.String(),
			SessionId:            f.SessAID.String(),
			CheckpointId:         cp,
			ExpectedGitTreeSha:   tree,
			ExpectedFencingToken: fence,
			Items: []*hubv1.ApprovalItemInput{{
				MessageBlockId:        f.BlkA2.String(),
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"git status"}`,
			}},
		}
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base("", "abc123tree", 7))); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing checkpoint error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base(f.CpAID.String(), "", 7))); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing tree error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base(f.CpAID.String(), "abc123tree", 0))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("missing fencing error = %v, want FailedPrecondition", err)
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base(f.CpAID.String(), "different-tree", 7))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("mismatched checkpoint tree error = %v, want FailedPrecondition", err)
	}

	// Legacy mixed-validity rows inserted directly remain readable via the
	// recovery projection but are deterministically rejected for new execution
	// by the runtime/Hub claim validation (never silently accepted).
	batchID := uuid.New()
	legacyBound, legacyUnbound := uuid.New(), uuid.New()
	msgID := uuid.New()
	blk1, blk2 := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`,
			msgID, f.SessAID, f.WsAID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2, device_id=$3, execution_fencing_token=7 WHERE id=$1`,
			f.SessAID, msgID, f.ExecDevID); err != nil {
			return err
		}
		for i, pair := range []struct {
			block, appr uuid.UUID
			tree        any
		}{
			{blk1, legacyBound, "abc123tree"},
			{blk2, legacyUnbound, nil},
		} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
				VALUES ($1,$2,$3,$4,$5,'tool_use',$6,'{"tool_name":"bash","arguments":{"command":"git status"}}'::jsonb)`,
				pair.block, msgID, f.SessAID, f.WsAID, i, fmt.Sprintf("legacy-call-%d", i)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot,
					status, checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at
				) VALUES ($1,$2,$3,$4,'bash','{"command":"git status"}'::jsonb,'approved',$5,$6,5,$7, now() + interval '15 minutes')`,
				pair.appr, f.WsAID, f.SessAID, pair.block, f.CpAID, pair.tree, batchID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed legacy mixed batch: %v", err)
	}
	listed, err := svc.ListSessionApprovals(execScope, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(),
	}))
	if err != nil {
		t.Fatalf("ListSessionApprovals legacy: %v", err)
	}
	seenBound, seenUnbound := false, false
	for _, a := range listed.Msg.GetApprovals() {
		if a.GetId() == legacyBound.String() && a.GetCheckpointId() == f.CpAID.String() && a.GetExpectedFencingToken() == 5 {
			seenBound = true
		}
		if a.GetId() == legacyUnbound.String() && a.GetExpectedGitTreeSha() == "" {
			seenUnbound = true
		}
	}
	if !seenBound || !seenUnbound {
		t.Fatalf("legacy mixed validity batch was not preserved/readable: bound=%v unbound=%v", seenBound, seenUnbound)
	}
	// The unbound sibling cannot be claimed/executed.
	fp, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status"}`))
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(),
		ApprovalId: legacyUnbound.String(), MessageBlockId: blk2.String(),
		ToolCallId: "legacy-call-1", ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("legacy unbound claim error = %v, want FailedPrecondition", err)
	}
}

func queryClaimStatus(t *testing.T, pool *pgxpool.Pool, approvalID uuid.UUID) (string, bool) {
	t.Helper()
	var status string
	err := pool.QueryRow(context.Background(), `SELECT status FROM approval_execution_claims WHERE approval_id=$1`, approvalID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return status, true
}

func queryClaimFingerprint(t *testing.T, pool *pgxpool.Pool, approvalID uuid.UUID) (string, string) {
	t.Helper()
	var status, fp string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, arguments_fingerprint FROM approval_execution_claims WHERE approval_id=$1`, approvalID,
	).Scan(&status, &fp); err != nil {
		t.Fatalf("query claim identity: %v", err)
	}
	return status, fp
}

func TestClaimRejectsSupersededBranchHead(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})

	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	// Head moves between node revalidation and claim.
	newHead := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'user','completed')`, newHead, f.SessAID, f.WsAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2 WHERE id=$1`, f.SessAID, newHead)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
		MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "stale_branch_head") {
		t.Fatalf("moved-head claim error = %v, want FailedPrecondition stale_branch_head", err)
	}
	if status, found := queryClaimStatus(t, sysPool, approvalID); !found || status != "authorized" {
		t.Fatalf("moved-head claim mutated claim row: status=%q found=%v, want authorized", status, found)
	}

	// Between two claims of one multi-tool batch: first succeeds, head moves,
	// second must be rejected without being created/claimed.
	headerMsg := uuid.New()
	var firstBlock, secondBlock, firstApproval, secondApproval uuid.UUID
	fpBoth, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status"}`))
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		// Restore the session to a worktree lease/epoch matching the fixture.
		var wtID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT worktree_id FROM sessions WHERE id=$1`, f.SessAID).Scan(&wtID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`, headerMsg, f.SessAID, f.WsAID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2, device_id=$3, execution_fencing_token=7, execution_deadline_at=clock_timestamp()+interval '15 minutes' WHERE id=$1`, f.SessAID, headerMsg, f.ExecDevID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE worktrees SET status='active', lease_session_id=$2, lease_device_id=$3, lease_expires_at=clock_timestamp()+interval '15 minutes', fencing_token=7 WHERE id=$1 AND workspace_id=$4`, wtID, f.SessAID, f.ExecDevID, f.WsAID); err != nil {
			return err
		}
		firstBlock, secondBlock = uuid.New(), uuid.New()
		firstApproval, secondApproval = uuid.New(), uuid.New()
		batchID := uuid.New()
		for i, item := range []struct {
			block, appr uuid.UUID
			call        string
		}{{firstBlock, firstApproval, "multi-1"}, {secondBlock, secondApproval, "multi-2"}} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
				VALUES ($1,$2,$3,$4,$5,'tool_use',$6,'{"tool_name":"bash","arguments":{"command":"git status"}}'::jsonb)`,
				item.block, headerMsg, f.SessAID, f.WsAID, i, item.call); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot, status,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token, approval_batch_id, expires_at
				) VALUES ($1,$2,$3,$4,'bash','{"command":"git status"}'::jsonb,'approved',$5,'abc123tree',5,$6, now()+interval '15 minutes')`,
				item.appr, f.WsAID, f.SessAID, item.block, f.CpAID, batchID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO approval_execution_claims (
					approval_id, workspace_id, session_id, device_id, message_block_id,
					tool_call_id, tool_name, arguments_fingerprint, status
				) VALUES ($1,$2,$3,$4,$5,$6,'bash',$7,'authorized')`,
				item.appr, f.WsAID, f.SessAID, f.ExecDevID, item.block, item.call, fpBoth); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed multi-tool batch: %v", err)
	}
	firstResp, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: firstApproval.String(),
		MessageBlockId: firstBlock.String(), ToolCallId: "multi-1", ToolName: "bash",
		ArgumentsFingerprint: fpBoth, FencingToken: 7,
	}))
	if err != nil || firstResp.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED {
		t.Fatalf("first batch claim = %+v err=%v, want CREATED", firstResp, err)
	}
	movedHead := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'tool','completed')`, movedHead, f.SessAID, f.WsAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2 WHERE id=$1`, f.SessAID, movedHead)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: secondApproval.String(),
		MessageBlockId: secondBlock.String(), ToolCallId: "multi-2", ToolName: "bash",
		ArgumentsFingerprint: fpBoth, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "stale_branch_head") {
		t.Fatalf("second claim after head move error = %v, want FailedPrecondition stale_branch_head", err)
	}
	if status, found := queryClaimStatus(t, sysPool, secondApproval); !found || status != "authorized" {
		t.Fatalf("second approval claim mutated: status=%q found=%v, want authorized", status, found)
	}
}

func TestClaimRequiresLiveWorktreeLease(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, sysPool *pgxpool.Pool, f testhub.ApprovalFixtures)
	}{
		{
			name: "released lease retaining fencing number",
			mutate: func(t *testing.T, sysPool *pgxpool.Pool, f testhub.ApprovalFixtures) {
				if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `UPDATE worktrees SET lease_session_id=NULL, lease_device_id=NULL, lease_expires_at=NULL WHERE id=(SELECT worktree_id FROM sessions WHERE id=$1)`, f.SessAID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "expired lease without new acquisition",
			mutate: func(t *testing.T, sysPool *pgxpool.Pool, f testhub.ApprovalFixtures) {
				if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `UPDATE worktrees SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=(SELECT worktree_id FROM sessions WHERE id=$1)`, f.SessAID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "wrong holder session",
			mutate: func(t *testing.T, sysPool *pgxpool.Pool, f testhub.ApprovalFixtures) {
				if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
					other := uuid.New()
					if _, err := tx.Exec(ctx, `INSERT INTO sessions (id, workspace_id, agent_id, status) VALUES ($1,$2,$3,'active')`, other, f.WsAID, f.AgentAID); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, `UPDATE worktrees SET lease_session_id=$2 WHERE id=(SELECT worktree_id FROM sessions WHERE id=$1)`, f.SessAID, other)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "concurrent takeover advanced epoch",
			mutate: func(t *testing.T, sysPool *pgxpool.Pool, f testhub.ApprovalFixtures) {
				if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
					other := uuid.New()
					var wtID uuid.UUID
					if err := tx.QueryRow(ctx, `SELECT worktree_id FROM sessions WHERE id=$1`, f.SessAID).Scan(&wtID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO sessions (id, workspace_id, agent_id, device_id, worktree_id, status) VALUES ($1,$2,$3,$4,$5,'active')`,
						other, f.WsAID, f.AgentAID, f.ExecDevID, wtID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE worktrees SET lease_session_id=NULL, lease_device_id=NULL, lease_expires_at=NULL WHERE id=$1`, wtID); err != nil {
						return err
					}
					var acquired bool
					var token int64
					if err := tx.QueryRow(ctx, `
						SELECT acquired, fencing_token FROM worktree_lease_acquire($1,$2,$3,NULL,60,120)`,
						wtID, other, f.ExecDevID).Scan(&acquired, &token); err != nil {
						return err
					}
					if !acquired || token != 8 {
						return fmt.Errorf("takeover acquire = %v token %d, want token 8", acquired, token)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sysPool, appPool := db.OpenTestPools(t)
			f := testhub.SeedApprovalFixtures(t, sysPool)
			ctx := context.Background()
			svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
			if err != nil {
				t.Fatal(err)
			}
			execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
			approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
			var callID string
			if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
				t.Fatal(err)
			}
			tc.mutate(t, sysPool, f)
			if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
				WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
				MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
				ArgumentsFingerprint: fp, FencingToken: 7,
			})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("stale lease claim error = %v, want FailedPrecondition", err)
			}
			if status, found := queryClaimStatus(t, sysPool, approvalID); !found || status != "authorized" {
				t.Fatalf("stale lease claim mutated row: status=%q found=%v, want authorized", status, found)
			}
		})
	}
}

func TestLegacyCutoverApprovalFailsClosedWithoutClaim(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{noClaim: true})
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
		MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "legacy_cutover") {
		t.Fatalf("legacy claim error = %v, want FailedPrecondition legacy_cutover", err)
	}
	if _, found := queryClaimStatus(t, sysPool, approvalID); found {
		t.Fatal("legacy approval claim request created a claim row")
	}
	getResp, err := svc.GetApprovalExecution(execScope, connect.NewRequest(&hubv1.GetApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(), FencingToken: 7,
	}))
	if err != nil || getResp.Msg.GetFound() {
		t.Fatalf("legacy GetApprovalExecution = %+v err=%v, want not found", getResp, err)
	}
}

func TestCreateApprovalBatchClaimProtocolCutover(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET device_id=$2 WHERE id=$1`, f.SessAID, f.ExecDevID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})

	// Version 1 creates authorized claim rows atomically with the batch.
	resp, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(),
		CheckpointId: f.CpAID.String(), ExpectedGitTreeSha: "abc123tree", ExpectedFencingToken: 7,
		ExecutionClaimProtocolVersion: approval.ExecutionClaimProtocolVersion,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId: f.BlkA2.String(), ToolName: "bash",
			ArgumentsSnapshotJson: `{"command":"git status"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch protocol v1: %v", err)
	}
	if len(resp.Msg.GetApprovals()) != 1 {
		t.Fatalf("approvals = %d, want 1", len(resp.Msg.GetApprovals()))
	}
	approvedID, _ := uuid.Parse(resp.Msg.GetApprovals()[0].GetId())
	status, found := queryClaimStatus(t, sysPool, approvedID)
	if !found || status != "authorized" {
		t.Fatalf("protocol batch claim = status %q found=%v, want authorized", status, found)
	}
	var claimBlock, claimCall, claimTool, claimFP string
	var claimDevice uuid.UUID
	if err := sysPool.QueryRow(ctx, `
		SELECT message_block_id::text, tool_call_id, tool_name, arguments_fingerprint, device_id
		FROM approval_execution_claims WHERE approval_id=$1`, approvedID,
	).Scan(&claimBlock, &claimCall, &claimTool, &claimFP, &claimDevice); err != nil {
		t.Fatal(err)
	}
	wantFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status"}`))
	if claimBlock != f.BlkA2.String() || claimCall != "call-a2" || claimTool != "bash" || claimFP != wantFP || claimDevice != f.ExecDevID {
		t.Fatalf("authorized claim identity = block=%s call=%s tool=%s fp=%s dev=%s", claimBlock, claimCall, claimTool, claimFP, claimDevice)
	}

	// Version 0 (old node) creates a legacy batch with no claim rows.
	legacyBlock := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var msgID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM messages WHERE session_id=$1 LIMIT 1`, f.SessAID).Scan(&msgID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			VALUES ($1,$2,$3,$4,7,'tool_use','legacy-cutover','{"tool_name":"bash","arguments":{"command":"echo legacy"}}'::jsonb)`,
			legacyBlock, msgID, f.SessAID, f.WsAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2 WHERE id=$1`, f.SessAID, msgID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	legacyResp, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(),
		CheckpointId: f.CpAID.String(), ExpectedGitTreeSha: "abc123tree", ExpectedFencingToken: 7,
		ExecutionClaimProtocolVersion: 0,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId: legacyBlock.String(), ToolName: "bash",
			ArgumentsSnapshotJson: `{"command":"echo legacy"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch legacy: %v", err)
	}
	legacyID, _ := uuid.Parse(legacyResp.Msg.GetApprovals()[0].GetId())
	if status, found := queryClaimStatus(t, sysPool, legacyID); found {
		t.Fatalf("legacy batch unexpectedly created claim row status %q", status)
	}
	if _, err := sysPool.Exec(ctx, `UPDATE tool_approvals SET status='approved', decided_at=now() WHERE id=$1`, legacyID); err != nil {
		t.Fatal(err)
	}
	// Advance the session/worktree epoch as a real node re-acquiring after
	// approval would, then attempt the claim; the missing claim row is the
	// sole reason for fail-closed rejection.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var wtID *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT worktree_id FROM sessions WHERE id=$1`, f.SessAID).Scan(&wtID); err != nil {
			return err
		}
		if wtID == nil {
			id := uuid.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, status)
				VALUES ($1,$2,$3,$4,$5,'agent/legacy','main',repeat('b',40),'active')`,
				id, f.WsAID, f.ExecDevID, "legacy-wt-"+id.String(), "/tmp/legacy-"+id.String()); err != nil {
				return err
			}
			wtID = &id
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token=8, device_id=$2, worktree_id=$3, execution_deadline_at=clock_timestamp()+interval '15 minutes' WHERE id=$1`, f.SessAID, f.ExecDevID, *wtID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE worktrees SET status='active', device_id=$2, lease_session_id=$1, lease_device_id=$2, lease_expires_at=clock_timestamp()+interval '15 minutes', fencing_token=8 WHERE id=$3 AND workspace_id=$4`, f.SessAID, f.ExecDevID, *wtID, f.WsAID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: legacyID.String(),
		MessageBlockId: legacyBlock.String(), ToolCallId: "legacy-cutover", ToolName: "bash",
		ArgumentsFingerprint: mustFingerprint(t, `{"command":"echo legacy"}`), FencingToken: 8,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "legacy_cutover") {
		t.Fatalf("legacy batch claim error = %v, want legacy_cutover", err)
	}
}

// TestCreateResolveModifiedClaimServiceFlowIntegration runs the exact claim
// protocol v1 sequence: CreateApprovalBatch (authorized claim bound to the
// original snapshot) -> ResolveApproval(MODIFIED_APPROVED) -> Claim with the
// modified args. The modified claim must succeed exactly once and execute once,
// the original-args claim must be rejected, conflicting/idempotent repeats must
// not mutate the claim, and a legacy approval without a claim row updates zero
// rows safely.
func TestCreateResolveModifiedClaimServiceFlowIntegration(t *testing.T) {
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
	if err := sysPool.QueryRow(ctx, `SELECT message_id FROM message_blocks WHERE id=$1`, f.BlkA2).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	wtID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, status)
			VALUES ($1,$2,$3,$4,$5,'agent/modified','main',repeat('c',40),'active')`,
			wtID, f.WsAID, f.ExecDevID, "modified-wt-"+wtID.String(), "/tmp/modified-"+wtID.String()); err != nil {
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
		t.Fatalf("prepare claim session: %v", err)
	}

	created, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(),
		CheckpointId: f.CpAID.String(), ExpectedGitTreeSha: "abc123tree", ExpectedFencingToken: 7,
		ExecutionClaimProtocolVersion: approval.ExecutionClaimProtocolVersion,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId: f.BlkA2.String(), ToolId: f.ToolAID.String(), ToolName: "bash",
			ArgumentsSnapshotJson: `{"command":"git status"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch v1: %v", err)
	}
	approvalID, err := uuid.Parse(created.Msg.GetApprovals()[0].GetId())
	if err != nil {
		t.Fatal(err)
	}
	originalFP := mustFingerprint(t, `{"command":"git status"}`)
	modifiedFP := mustFingerprint(t, `{"command":"git status -s"}`)
	if status, fp := queryClaimFingerprint(t, sysPool, approvalID); status != "authorized" || fp != originalFP {
		t.Fatalf("batch claim = %q/%s, want authorized/%s", status, fp, originalFP)
	}

	resolved, err := svc.ResolveApproval(userScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: approvalID.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status -s"}`,
		DecisionNote:          "safe read-only variant",
		IdempotencyKey:        "modified-flow-resolve-" + approvalID.String(),
	}))
	if err != nil || !resolved.Msg.GetWonCas() {
		t.Fatalf("ResolveApproval modified = %+v err=%v", resolved, err)
	}
	if resolved.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED {
		t.Fatalf("resolved status = %s, want MODIFIED_APPROVED", resolved.Msg.GetApproval().GetStatus())
	}
	if status, fp := queryClaimFingerprint(t, sysPool, approvalID); status != "authorized" || fp != modifiedFP {
		t.Fatalf("claim after modified resolve = %q/%s, want authorized/%s", status, fp, modifiedFP)
	}

	// Idempotent replay returns the original resolution without mutating.
	replay, err := svc.ResolveApproval(userScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: approvalID.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status -s"}`,
		DecisionNote:          "safe read-only variant",
		IdempotencyKey:        "modified-flow-resolve-" + approvalID.String(),
	}))
	if err != nil || replay.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED {
		t.Fatalf("ResolveApproval idempotent replay = %+v err=%v", replay, err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, approvalID); status != "authorized" || fp != modifiedFP {
		t.Fatalf("claim after replay = %q/%s, want authorized/%s", status, fp, modifiedFP)
	}

	// A conflicting repeat (different modified arguments, no idempotency key)
	// must not win CAS and must not silently mutate the claim fingerprint.
	conflict, err := svc.ResolveApproval(userScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: approvalID.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status --porcelain --ignored"}`,
	}))
	if err != nil || conflict.Msg.GetWonCas() {
		t.Fatalf("conflicting ResolveApproval = %+v err=%v, want won_cas=false", conflict, err)
	}
	if conflict.Msg.GetApproval().GetModifiedArgumentsJson() != `{"command": "git status -s"}` &&
		!strings.Contains(conflict.Msg.GetApproval().GetModifiedArgumentsJson(), "git status -s") {
		t.Fatalf("conflicting repeat changed stored modified args: %q", conflict.Msg.GetApproval().GetModifiedArgumentsJson())
	}
	if status, fp := queryClaimFingerprint(t, sysPool, approvalID); status != "authorized" || fp != modifiedFP {
		t.Fatalf("claim after conflicting repeat = %q/%s, want authorized/%s", status, fp, modifiedFP)
	}

	claim7 := func(fp string) (*connect.Response[hubv1.ClaimApprovalExecutionResponse], error) {
		return svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			MessageBlockId: f.BlkA2.String(), ToolCallId: "call-a2", ToolName: "bash",
			ArgumentsFingerprint: fp, FencingToken: 7,
		}))
	}
	if _, err := claim7(originalFP); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("original-args claim error = %v, want FailedPrecondition", err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, approvalID); status != "authorized" || fp != modifiedFP {
		t.Fatalf("rejected original-args claim mutated row: %q/%s", status, fp)
	}
	if _, err := claim7(modifiedFP); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("pre-advance modified-args claim error = %v, want FailedPrecondition", err)
	}
	// Simulate the node acquiring the next execution epoch after the approval
	// pause; the claim fencing token must advance past the approval epoch.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token=8 WHERE id=$1`, f.SessAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE worktrees SET fencing_token=8 WHERE id=$1 AND workspace_id=$2`, wtID, f.WsAID)
		return err
	}); err != nil {
		t.Fatalf("advance execution epoch: %v", err)
	}
	claim := func(fp string) (*connect.Response[hubv1.ClaimApprovalExecutionResponse], error) {
		return svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			MessageBlockId: f.BlkA2.String(), ToolCallId: "call-a2", ToolName: "bash",
			ArgumentsFingerprint: fp, FencingToken: 8,
		}))
	}
	claimed, err := claim(modifiedFP)
	if err != nil || claimed.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED {
		t.Fatalf("modified-args claim = %+v err=%v, want CREATED", claimed, err)
	}
	// Duplicate identical claim is in-flight (no second execution reserved).
	duplicate, err := claim(modifiedFP)
	if err != nil || duplicate.Msg.GetState() != hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT {
		t.Fatalf("duplicate modified claim = %+v err=%v, want IN_FLIGHT", duplicate, err)
	}
	completed, err := svc.CompleteApprovalExecution(execScope, connect.NewRequest(&hubv1.CompleteApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
		FencingToken: 8, ResultContent: "modified result",
	}))
	if err != nil || completed.Msg.GetExecution().GetStatus() != hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED {
		t.Fatalf("CompleteApprovalExecution modified = %+v err=%v", completed, err)
	}
	if status, fp := queryClaimFingerprint(t, sysPool, approvalID); status != "completed" || fp != modifiedFP {
		t.Fatalf("final claim = %q/%s, want completed/%s", status, fp, modifiedFP)
	}

	// Legacy/no-claim approval: resolving MODIFIED_APPROVED updates zero rows
	// safely and never creates a claim row.
	if status, _ := queryClaimStatus(t, sysPool, approvalID); status != "completed" {
		t.Fatalf("completed claim status = %q", status)
	}
	legacyBlock, legacyApproval := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			VALUES ($1,$2,$3,$4,9,'tool_use','legacy-modified-call','{"tool_name":"bash","arguments":{"command":"git status"}}'::jsonb)`,
			legacyBlock, msgID, f.SessAID, f.WsAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_id, tool_name, arguments_snapshot,
				status, checkpoint_id, expected_git_tree_sha, expected_fencing_token, expires_at
			) VALUES ($1,$2,$3,$4,$5,'bash','{"command":"git status"}'::jsonb,'pending',$6,'abc123tree',7, now() + interval '10 minutes')`,
			legacyApproval, f.WsAID, f.SessAID, legacyBlock, f.ToolAID, f.CpAID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	legacyResolved, err := svc.ResolveApproval(userScope, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.WsAID.String(), ApprovalId: legacyApproval.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status -s"}`,
	}))
	if err != nil || !legacyResolved.Msg.GetWonCas() {
		t.Fatalf("legacy no-claim modified resolve = %+v err=%v", legacyResolved, err)
	}
	if _, found := queryClaimStatus(t, sysPool, legacyApproval); found {
		t.Fatal("legacy modified resolve unexpectedly created a claim row")
	}
}

func mustFingerprint(t *testing.T, raw string) string {
	t.Helper()
	fp, err := protocol.RedactedJSONFingerprint([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func TestCompleteApprovalExecutionRedactsAndBoundsPayload(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})

	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
		MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); err != nil {
		t.Fatalf("claim: %v", err)
	}
	completeReq := func(content, full, meta string) *connect.Request[hubv1.CompleteApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.CompleteApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			FencingToken: 7, ResultContent: content, ResultFullOutput: full,
			ResultIsError: true, ResultMetadataJson: meta,
		})
	}
	secret := "sk-ant-api03-secretvalue1234567890"
	completed, err := svc.CompleteApprovalExecution(execScope, completeReq(
		"error: "+secret, "full "+secret, `{"detail":"`+secret+`"}`,
	))
	if err != nil {
		t.Fatalf("complete secret-bearing result: %v", err)
	}
	ex := completed.Msg.GetExecution()
	if strings.Contains(ex.GetResultContent(), secret) || strings.Contains(ex.GetResultFullOutput(), secret) ||
		strings.Contains(ex.GetResultMetadataJson(), secret) {
		t.Fatalf("completion response leaked secret: %+v", ex)
	}
	if !strings.Contains(ex.GetResultContent(), "[REDACTED]") || !strings.Contains(ex.GetResultMetadataJson(), "[REDACTED]") {
		t.Fatalf("completion response not redacted as expected: %+v", ex)
	}
	var rawResult string
	if err := sysPool.QueryRow(ctx, `SELECT result::text FROM approval_execution_claims WHERE approval_id=$1`, approvalID).Scan(&rawResult); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawResult, secret) {
		t.Fatalf("persisted claim result leaked secret: %s", rawResult)
	}

	// Non-object metadata is rejected.
	for _, meta := range []string{`[1,2]`, `"str"`, `null`, `42`} {
		if _, err := svc.CompleteApprovalExecution(execScope, completeReq("ok", "", meta)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("metadata %s error = %v, want InvalidArgument", meta, err)
		}
	}
	// Per-field and aggregate byte limits are enforced.
	if _, err := svc.CompleteApprovalExecution(execScope, completeReq(strings.Repeat("a", (64<<10)+1), "", "")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized content error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CompleteApprovalExecution(execScope, completeReq("ok", strings.Repeat("a", (1<<20)+1), "")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized full output error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CompleteApprovalExecution(execScope, completeReq("ok", "", `{"x":"`+strings.Repeat("a", 16<<10)+`"}`)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized metadata error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CompleteApprovalExecution(execScope, completeReq(strings.Repeat("a", 64<<10), strings.Repeat("b", 1<<20), "")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized aggregate result error = %v, want InvalidArgument", err)
	}
}

// TestCompleteApprovalExecutionOversizedStillRejectedWhileClaimed proves the
// Hub keeps hard bounds even after node-side truncation: an oversized raw
// completion is rejected cleanly with InvalidArgument, the claim remains
// claimed (not corrupted/completed), and a bounded completion then succeeds.
func TestCompleteApprovalExecutionOversizedStillRejectedWhileClaimed(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
		MessageBlockId: blockID.String(), ToolCallId: callID, ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); err != nil {
		t.Fatalf("claim: %v", err)
	}
	complete := func(content, full, meta string) *connect.Request[hubv1.CompleteApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.CompleteApprovalExecutionRequest{
			WorkspaceId: f.WsAID.String(), SessionId: f.SessAID.String(), ApprovalId: approvalID.String(),
			FencingToken: 7, ResultContent: content, ResultFullOutput: full, ResultMetadataJson: meta,
		})
	}
	oversized := []struct {
		name string
		req  *connect.Request[hubv1.CompleteApprovalExecutionRequest]
	}{
		{"content", complete(strings.Repeat("a", protocol.ApprovalExecutionContentLimit+1), "", "")},
		{"full output", complete("ok", strings.Repeat("b", protocol.ApprovalExecutionFullOutputLimit+1), "")},
		{"metadata", complete("ok", "", `{"x":"`+strings.Repeat("c", protocol.ApprovalExecutionMetadataLimit+1)+`"}`)},
		{"aggregate", complete(strings.Repeat("a", protocol.ApprovalExecutionContentLimit), strings.Repeat("b", protocol.ApprovalExecutionFullOutputLimit), "")},
	}
	for _, tc := range oversized {
		if _, err := svc.CompleteApprovalExecution(execScope, tc.req); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("oversized %s completion error = %v, want InvalidArgument", tc.name, err)
		}
		if status, found := queryClaimStatus(t, sysPool, approvalID); !found || status != "claimed" {
			t.Fatalf("oversized %s mutated claim: status=%q found=%v, want claimed", tc.name, status, found)
		}
	}
	completed, err := svc.CompleteApprovalExecution(execScope, complete("bounded", "", ""))
	if err != nil || completed.Msg.GetExecution().GetStatus() != hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED {
		t.Fatalf("bounded completion after rejections = %+v err=%v", completed, err)
	}
}
