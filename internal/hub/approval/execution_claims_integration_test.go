package approval_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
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
}

func seedClaimApproval(t *testing.T, sysPool *pgxpool.Pool, f pgFixtures, opts claimApprovalSeed) (approvalID, blockID uuid.UUID, fingerprint string) {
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
		cp := f.cpAID
		tree := "abc123tree"
		fence := int64(5)
		opts.checkpointID, opts.treeSHA, opts.expectedFence = &cp, &tree, &fence
	}
	ctx := context.Background()
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET device_id = $2, status = 'active', execution_fencing_token = $3 WHERE id = $1`,
			f.sessAID, f.execDevID, opts.fencing); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`,
			msgID, f.sessAID, f.wsAID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, f.sessAID, msgID); err != nil {
			return err
		}
		payload := fmt.Sprintf(`{"tool_name":"bash","arguments":%s}`, opts.args)
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			VALUES ($1,$2,$3,$4,0,'tool_use',$5,$6::jsonb)`,
			blockID, msgID, f.sessAID, f.wsAID, opts.callID, payload); err != nil {
			return err
		}
		var modified any
		if opts.modifiedArgs != "" {
			modified = opts.modifiedArgs
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name,
				arguments_snapshot, status, modified_arguments,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at
			) VALUES ($1,$2,$3,$4,'bash',$5::jsonb,$6,$7::jsonb,$8,$9,$10,$11, now() + interval '15 minutes')`,
			approvalID, f.wsAID, f.sessAID, blockID, opts.args, opts.status, modified,
			opts.checkpointID, opts.treeSHA, opts.expectedFence, uuid.New())
		return err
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
	f := seedPGFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := approval.WithScope(ctx, db.Scope{DeviceID: &f.execDevID, WorkspaceID: &f.wsAID})
	roScope := approval.WithScope(ctx, db.Scope{DeviceID: &f.roDevID, WorkspaceID: &f.wsAID})

	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	baseClaim := func(fingerprint, callID string) *connect.Request[hubv1.ClaimApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId:          f.wsAID.String(),
			SessionId:            f.sessAID.String(),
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

	// Get before any claim.
	getResp, err := svc.GetApprovalExecution(execScope, connect.NewRequest(&hubv1.GetApprovalExecutionRequest{
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: approvalID.String(), FencingToken: 7,
	}))
	if err != nil || getResp.Msg.GetFound() {
		t.Fatalf("Get before claim = %+v err=%v, want not found", getResp, err)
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
			WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: approvalID.String(),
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
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: approvalID.String(), FencingToken: 7,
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
	f := seedPGFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := approval.WithScope(ctx, db.Scope{DeviceID: &f.execDevID, WorkspaceID: &f.wsAID})
	roScope := approval.WithScope(ctx, db.Scope{DeviceID: &f.roDevID, WorkspaceID: &f.wsAID})
	extraDev := newExtraExecDevice(t, sysPool, f.wsAID)
	extraScope := approval.WithScope(ctx, db.Scope{DeviceID: &extraDev, WorkspaceID: &f.wsAID})

	approvalID, blockID, fp := seedClaimApproval(t, sysPool, f, claimApprovalSeed{})
	var callID string
	if err := sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, blockID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	claim := func(fence int64, call string, fingerprint string) *connect.Request[hubv1.ClaimApprovalExecutionRequest] {
		return connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
			WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: approvalID.String(),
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
		WorkspaceId: f.wsAID.String(), SessionId: uuid.NewString(), ApprovalId: approvalID.String(),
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
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: pendingID.String(),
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
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: unboundID.String(),
		MessageBlockId: unboundBlock.String(), ToolCallId: unboundCall, ToolName: "bash",
		ArgumentsFingerprint: pendingFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unbound legacy approval claim error = %v, want FailedPrecondition", err)
	}
	sameEpochID, sameEpochBlock, sameEpochFP := seedClaimApproval(t, sysPool, f, claimApprovalSeed{fencing: 7, expectedFence: ptr64(7)})
	var sameEpochCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, sameEpochBlock).Scan(&sameEpochCall)
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: sameEpochID.String(),
		MessageBlockId: sameEpochBlock.String(), ToolCallId: sameEpochCall, ToolName: "bash",
		ArgumentsFingerprint: sameEpochFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("epoch-equal claim error = %v, want FailedPrecondition", err)
	}

	// Modified-approved effective arguments are fingerprinted, while the block
	// remains bound to the original approval snapshot.
	modID, modBlock, modFP := seedClaimApproval(t, sysPool, f, claimApprovalSeed{
		status: "modified_approved", modifiedArgs: `{"command":"git status -s"}`,
	})
	var modCall string
	_ = sysPool.QueryRow(ctx, `SELECT tool_call_id FROM message_blocks WHERE id=$1`, modBlock).Scan(&modCall)
	originalFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"command":"git status"}`))
	if _, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: modID.String(),
		MessageBlockId: modBlock.String(), ToolCallId: modCall, ToolName: "bash",
		ArgumentsFingerprint: originalFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("modified approval old fingerprint error = %v, want FailedPrecondition", err)
	}
	if resp, err := svc.ClaimApprovalExecution(execScope, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: modID.String(),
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
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(), ApprovalId: mutBlockID.String(),
		MessageBlockId: mutBlock.String(), ToolCallId: mutCall, ToolName: "bash",
		ArgumentsFingerprint: mutFP, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("mutated block payload claim error = %v, want FailedPrecondition", err)
	}
}

func ptr64(v int64) *int64 { return &v }

func TestCreateApprovalBatchRequiresBindingsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedPGFixtures(t, sysPool)
	ctx := context.Background()
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatal(err)
	}
	execScope := approval.WithScope(ctx, db.Scope{DeviceID: &f.execDevID, WorkspaceID: &f.wsAID})
	base := func(cp, tree string, fence int64) *hubv1.CreateApprovalBatchRequest {
		return &hubv1.CreateApprovalBatchRequest{
			WorkspaceId:          f.wsAID.String(),
			SessionId:            f.sessAID.String(),
			CheckpointId:         cp,
			ExpectedGitTreeSha:   tree,
			ExpectedFencingToken: fence,
			Items: []*hubv1.ApprovalItemInput{{
				MessageBlockId:        f.blkA2.String(),
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"git status"}`,
			}},
		}
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base("", "abc123tree", 7))); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing checkpoint error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base(f.cpAID.String(), "", 7))); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing tree error = %v, want InvalidArgument", err)
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base(f.cpAID.String(), "abc123tree", 0))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("missing fencing error = %v, want FailedPrecondition", err)
	}
	if _, err := svc.CreateApprovalBatch(execScope, connect.NewRequest(base(f.cpAID.String(), "different-tree", 7))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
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
			msgID, f.sessAID, f.wsAID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2, device_id=$3, execution_fencing_token=7 WHERE id=$1`,
			f.sessAID, msgID, f.execDevID); err != nil {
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
				pair.block, msgID, f.sessAID, f.wsAID, i, fmt.Sprintf("legacy-call-%d", i)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot,
					status, checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at
				) VALUES ($1,$2,$3,$4,'bash','{"command":"git status"}'::jsonb,'approved',$5,$6,5,$7, now() + interval '15 minutes')`,
				pair.appr, f.wsAID, f.sessAID, pair.block, f.cpAID, pair.tree, batchID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed legacy mixed batch: %v", err)
	}
	listed, err := svc.ListSessionApprovals(execScope, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(),
	}))
	if err != nil {
		t.Fatalf("ListSessionApprovals legacy: %v", err)
	}
	seenBound, seenUnbound := false, false
	for _, a := range listed.Msg.GetApprovals() {
		if a.GetId() == legacyBound.String() && a.GetCheckpointId() == f.cpAID.String() && a.GetExpectedFencingToken() == 5 {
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
		WorkspaceId: f.wsAID.String(), SessionId: f.sessAID.String(),
		ApprovalId: legacyUnbound.String(), MessageBlockId: blk2.String(),
		ToolCallId: "legacy-call-1", ToolName: "bash",
		ArgumentsFingerprint: fp, FencingToken: 7,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("legacy unbound claim error = %v, want FailedPrecondition", err)
	}
}
