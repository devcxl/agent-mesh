package approval_test

import (
	"context"
	"fmt"
	"github.com/devcxl/agent-mesh/internal/testhub"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func TestListSessionApprovalsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()

	otherDevID := uuid.New()
	wsBDevID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'other-exec-node', 'server_node', $4),
				($2, $5, 'wsb-exec-node', 'server_node', $4)`,
			otherDevID, wsBDevID,
			"fp-other-"+otherDevID.String(), f.AliceID,
			"fp-wsb-"+wsBDevID.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'),
				($2, $4, 'execute')`,
			otherDevID, wsBDevID, f.WsAID, f.WsBID,
		); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET device_id = $2 WHERE id = $1`, f.SessAID, f.ExecDevID)
		return err
	}); err != nil {
		t.Fatalf("seed list-session device fixtures: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{otherDevID, wsBDevID})
			return nil
		})
	})

	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}
	aliceWsA := auth.WithScope(ctx, db.Scope{UserID: &f.AliceID, WorkspaceID: &f.WsAID})
	execWsA := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	roWsA := auth.WithScope(ctx, db.Scope{DeviceID: &f.RoDevID, WorkspaceID: &f.WsAID})
	wrongDevWsA := auth.WithScope(ctx, db.Scope{DeviceID: &otherDevID, WorkspaceID: &f.WsAID})
	wsBDev := auth.WithScope(ctx, db.Scope{DeviceID: &wsBDevID, WorkspaceID: &f.WsBID})

	batchID := uuid.New()
	appr1, appr2 := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE sessions SET status = 'waiting_approval', execution_fencing_token = 9 WHERE id = $1`,
			f.SessAID); err != nil {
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
			appr1, appr2, f.WsAID, f.SessAID, f.BlkA1, f.BlkA2, batchID, f.CpAID)
		return err
	}); err != nil {
		t.Fatalf("seed session approvals: %v", err)
	}

	// Ordinary workspace readers, read-only grants, and a different device in
	// the same workspace never receive the recovery projection / live epoch.
	if _, err := svc.ListSessionApprovals(aliceWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(),
		SessionId:   f.SessAID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("ordinary user read error = %v, want PermissionDenied", err)
	}
	if _, err := svc.ListSessionApprovals(roWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(),
		SessionId:   f.SessAID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("read-only device read error = %v, want PermissionDenied", err)
	}
	if _, err := svc.ListSessionApprovals(wrongDevWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(),
		SessionId:   f.SessAID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("wrong-device read error = %v, want PermissionDenied", err)
	}
	if _, err := svc.ListSessionApprovals(wsBDev, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsBID.String(),
		SessionId:   f.SessAID.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-workspace device read error = %v, want NotFound", err)
	}

	resp, err := svc.ListSessionApprovals(execWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(),
		SessionId:   f.SessAID.String(),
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
	if resp.Msg.GetNextPageToken() != "" {
		t.Fatalf("unexpected next page token on small listing: %q", resp.Msg.GetNextPageToken())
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

	filtered, err := svc.ListSessionApprovals(execWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId:     f.WsAID.String(),
		SessionId:       f.SessAID.String(),
		ApprovalBatchId: strPtr(batchID.String()),
	}))
	if err != nil {
		t.Fatalf("ListSessionApprovals(batch): %v", err)
	}
	if len(filtered.Msg.GetApprovals()) != 2 {
		t.Fatalf("batch filtered approvals = %d, want 2", len(filtered.Msg.GetApprovals()))
	}

	if _, err := svc.ListSessionApprovals(execWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(),
		SessionId:   uuid.NewString(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown session error = %v, want NotFound", err)
	}
	if _, err := svc.ListSessionApprovals(execWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
		WorkspaceId: f.WsAID.String(),
		SessionId:   "not-a-uuid",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid session error = %v, want InvalidArgument", err)
	}
}

func TestListSessionApprovalsPaginationCompletenessIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()

	const total = 205
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET device_id = $2 WHERE id = $1`, f.SessAID, f.ExecDevID); err != nil {
			return err
		}
		msgID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status)
			VALUES ($1, $2, $3, 'assistant', 'completed')`, msgID, f.SessAID, f.WsAID); err != nil {
			return err
		}
		for i := 0; i < total; i++ {
			blockID := uuid.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
				VALUES ($1, $2, $3, $4, $5, 'tool_use', $6, '{"tool_name":"bash","arguments":{"command":"echo p"}}')`,
				blockID, msgID, f.SessAID, f.WsAID, i, fmt.Sprintf("page-call-%d", i)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_name,
					arguments_snapshot, status, approval_batch_id, expires_at, created_at
				) VALUES ($1, $2, $3, $4, 'bash', '{"command":"echo p"}', 'approved', $5,
				          now() + interval '15 minutes', now() - make_interval(secs => $6))`,
				uuid.New(), f.WsAID, f.SessAID, blockID, uuid.New(), i); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed paginated approvals: %v", err)
	}

	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}
	execWsA := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	seen := make(map[string]struct{}, total)
	pageToken := ""
	pages := 0
	for {
		resp, err := svc.ListSessionApprovals(execWsA, connect.NewRequest(&hubv1.ListSessionApprovalsRequest{
			WorkspaceId: f.WsAID.String(),
			SessionId:   f.SessAID.String(),
			PageSize:    200,
			PageToken:   pageToken,
		}))
		if err != nil {
			t.Fatalf("ListSessionApprovals page %d: %v", pages, err)
		}
		pages++
		for _, item := range resp.Msg.GetApprovals() {
			if _, dup := seen[item.GetId()]; dup {
				t.Fatalf("duplicate approval %s across pages", item.GetId())
			}
			seen[item.GetId()] = struct{}{}
		}
		pageToken = resp.Msg.GetNextPageToken()
		if pageToken == "" {
			break
		}
		if pages > 5 {
			t.Fatalf("pagination did not terminate")
		}
	}
	if len(seen) != total {
		t.Fatalf("complete retrieval got %d approvals across %d pages, want %d", len(seen), pages, total)
	}
	if pages != 2 {
		t.Fatalf("pages = %d, want 2 (200 + 5)", pages)
	}
}

func TestCreateApprovalBatchBindsToPersistedToolUseBlock(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)
	ctx := context.Background()

	bindBlockID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET device_id = $2 WHERE id = $1`, f.SessAID, f.ExecDevID); err != nil {
			return err
		}
		msgID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status)
			VALUES ($1, $2, $3, 'assistant', 'completed')`, msgID, f.SessAID, f.WsAID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			VALUES ($1, $2, $3, $4, 0, 'tool_use', 'bind-call-1',
			        '{"tool_name":"write_file","arguments":{"z":2,"a":1}}')`,
			bindBlockID, msgID, f.SessAID, f.WsAID)
		return err
	}); err != nil {
		t.Fatalf("seed binding block: %v", err)
	}

	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}
	execWsA := auth.WithScope(ctx, db.Scope{DeviceID: &f.ExecDevID, WorkspaceID: &f.WsAID})
	base := func(tool, args string) *hubv1.CreateApprovalBatchRequest {
		return &hubv1.CreateApprovalBatchRequest{
			WorkspaceId:          f.WsAID.String(),
			SessionId:            f.SessAID.String(),
			CheckpointId:         f.CpAID.String(),
			ExpectedGitTreeSha:   "abc123tree",
			ExpectedFencingToken: 7,
			Items: []*hubv1.ApprovalItemInput{{
				MessageBlockId:        bindBlockID.String(),
				ToolName:              tool,
				ArgumentsSnapshotJson: args,
			}},
		}
	}

	// Conflicting tool name or arguments are rejected; the approval row is not created.
	if _, err := svc.CreateApprovalBatch(execWsA, connect.NewRequest(base("bash", `{"z":2,"a":1}`))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("tool_name mismatch error = %v, want FailedPrecondition", err)
	}
	if _, err := svc.CreateApprovalBatch(execWsA, connect.NewRequest(base("write_file", `{"z":2,"a":999}`))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("arguments mismatch error = %v, want FailedPrecondition", err)
	}
	// Canonical normalization accepts equivalent formatting/key order.
	okResp, err := svc.CreateApprovalBatch(execWsA, connect.NewRequest(base("write_file", `{ "a": 1, "z": 2 }`)))
	if err != nil {
		t.Fatalf("canonical equivalent arguments rejected: %v", err)
	}
	if len(okResp.Msg.GetApprovals()) != 1 || okResp.Msg.GetApprovals()[0].GetToolName() != "write_file" {
		t.Fatalf("bound approval = %+v", okResp.Msg.GetApprovals())
	}
	var rows int
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM tool_approvals WHERE message_block_id = $1`, bindBlockID).Scan(&rows); err != nil {
		t.Fatalf("count bound approvals: %v", err)
	}
	if rows != 1 {
		t.Fatalf("persisted approvals for block = %d, want 1 (rejections must not persist)", rows)
	}

	// M2: >200 items is rejected consistently at creation.
	tooMany := base("write_file", `{"z":2,"a":1}`)
	tooMany.Items = make([]*hubv1.ApprovalItemInput, 0, 201)
	for i := 0; i < 201; i++ {
		tooMany.Items = append(tooMany.Items, &hubv1.ApprovalItemInput{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "write_file",
			ArgumentsSnapshotJson: `{"a":1}`,
		})
	}
	if _, err := svc.CreateApprovalBatch(execWsA, connect.NewRequest(tooMany)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf(">200 items error = %v, want InvalidArgument", err)
	}
}
