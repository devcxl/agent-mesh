package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
)

type gatewayFixtures struct {
	userID         uuid.UUID
	workspace      uuid.UUID
	otherUser      uuid.UUID
	otherWS        uuid.UUID
	deviceID       uuid.UUID
	agentID        uuid.UUID
	worktreeID     uuid.UUID
	sessionID      uuid.UUID
	session2ID     uuid.UUID
	m1, m2, m3, m4 uuid.UUID
	sibling        uuid.UUID
}

func seedGatewayFixtures(t *testing.T, sysPool *pgxpool.Pool) gatewayFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := gatewayFixtures{
		userID:     uuid.New(),
		workspace:  uuid.New(),
		otherUser:  uuid.New(),
		otherWS:    uuid.New(),
		deviceID:   uuid.New(),
		agentID:    uuid.New(),
		worktreeID: uuid.New(),
		sessionID:  uuid.New(),
		session2ID: uuid.New(),
		m1:         uuid.New(),
		m2:         uuid.New(),
		m3:         uuid.New(),
		m4:         uuid.New(),
		sibling:    uuid.New(),
	}
	provID := uuid.New()
	modelID := uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $3, 'Hub RPC Alice', 'owner'),
				($2, $4, 'Hub RPC Other', 'owner')`,
			f.userID, f.otherUser,
			"hub-rpc-alice-"+f.userID.String()+"@example.invalid",
			"hub-rpc-other-"+f.otherUser.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'hub-rpc-ws', $3, 'team'),
				($2, 'hub-rpc-other-ws', $4, 'team')`,
			f.workspace, f.otherWS, f.userID, f.otherUser,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $4, 'owner')`,
			f.workspace, f.otherWS, f.userID, f.otherUser,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $2, 'hub-rpc-node', 'server_node', $3)`,
			f.deviceID, "fp-"+f.deviceID.String(), f.userID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $2, 'execute')`,
			f.deviceID, f.workspace,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			provID, "hub-rpc-"+provID.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'm1', 'M1', 8192, 2048)`,
			modelID, provID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $2, 'hub-rpc-agent', $3, true)`,
			f.agentID, f.workspace, modelID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (
				id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha
			) VALUES ($1, $2, $3, 'hub-rpc-wt', '/tmp/hub-rpc-wt', 'feat/hub-rpcs', 'main', 'deadbeef')`,
			f.worktreeID, f.workspace, f.deviceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, device_id, worktree_id, status, execution_fencing_token
			) VALUES
				($1, $3, $4, $5, $6, 'active', 5),
				($2, $3, $4, $5, $6, 'active', 5)`,
			f.sessionID, f.session2ID, f.workspace, f.agentID, f.deviceID, f.worktreeID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status) VALUES
				($1, $4, NULL, 'user', 'completed'),
				($2, $4, $1, 'assistant', 'completed'),
				($3, $4, $2, 'tool', 'completed'),
				($6, $4, $3, 'user', 'completed'),
				($5, $4, $1, 'assistant', 'completed')`,
			f.m1, f.m2, f.m3, f.sessionID, f.sibling, f.m4,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (message_id, seq_index, block_type, content) VALUES
				($1, 0, 'text', 'hello'),
				($1, 1, 'text', 'world'),
				($2, 0, 'tool_result', 'ok'),
				($3, 0, 'text', 'follow up'),
				($4, 0, 'text', 'sibling')`,
			f.m2, f.m3, f.m4, f.sibling,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sessions SET head_message_id = $2, compacted_up_to_message_id = $3 WHERE id = $1`,
			f.sessionID, f.m4, f.m1,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE worktrees
			SET lease_session_id = $2, lease_device_id = $3,
			    lease_expires_at = now() + interval '5 minutes', fencing_token = 5
			WHERE id = $1`,
			f.worktreeID, f.sessionID, f.deviceID,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed gateway fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.workspace, f.otherWS})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, provID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, f.deviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.userID, f.otherUser})
			return nil
		})
	})
	return f
}

func startHubControlClient(t *testing.T, pool *pgxpool.Pool, scope db.Scope) hubv1connect.HubControlServiceClient {
	t.Helper()
	srv, err := NewServer(ServerConfig{
		Pool:           pool,
		ScopeExtractor: func(context.Context) (db.Scope, bool) { return scope, true },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubControlServiceHandler(srv))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return hubv1connect.NewHubControlServiceClient(ts.Client(), ts.URL)
}

func TestListMessagesBranchAndPaginationIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	resp, err := client.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId: f.sessionID.String(),
		Limit:     2,
	}))
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	msgs := resp.Msg.GetMessages()
	if len(msgs) != 2 || msgs[0].GetId() != f.m3.String() || msgs[1].GetId() != f.m4.String() {
		t.Fatalf("unexpected page: %+v", msgs)
	}
	if msgs[0].GetParentId() != f.m2.String() {
		t.Fatalf("m3 parent = %s, want %s", msgs[0].GetParentId(), f.m2)
	}
	if len(msgs[0].GetBlocks()) != 1 || msgs[0].GetBlocks()[0].GetContent() != "ok" {
		t.Fatalf("m3 blocks = %+v", msgs[0].GetBlocks())
	}
	if !msgs[0].GetBlocks()[0].GetIsFinal() {
		t.Fatalf("expected completed block to be final")
	}
	if resp.Msg.GetNextPageToken() == "" {
		t.Fatal("expected next_page_token for older page")
	}

	// Next page reaches the compaction boundary and returns nothing older.
	next, err := client.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId: f.sessionID.String(),
		PageToken: resp.Msg.GetNextPageToken(),
		Limit:     2,
	}))
	if err != nil {
		t.Fatalf("ListMessages page 2: %v", err)
	}
	if len(next.Msg.GetMessages()) != 1 || next.Msg.GetMessages()[0].GetId() != f.m2.String() {
		t.Fatalf("unexpected page 2: %+v", next.Msg.GetMessages())
	}
	if next.Msg.GetNextPageToken() != "" {
		t.Fatalf("expected no older page at compacted boundary, got %q", next.Msg.GetNextPageToken())
	}
	third, err := client.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId:       f.sessionID.String(),
		BeforeMessageId: f.m2.String(),
		Limit:           2,
	}))
	if err != nil {
		t.Fatalf("ListMessages page 3: %v", err)
	}
	if len(third.Msg.GetMessages()) != 0 {
		t.Fatalf("expected no messages at compacted boundary, got %+v", third.Msg.GetMessages())
	}

	// Forward direction walks toward the head after an explicit cursor.
	forward, err := client.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId:       f.sessionID.String(),
		BeforeMessageId: f.m2.String(),
		Limit:           10,
		Direction:       hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_FORWARD,
	}))
	if err != nil {
		t.Fatalf("ListMessages forward: %v", err)
	}
	fwd := forward.Msg.GetMessages()
	if len(fwd) != 2 || fwd[0].GetId() != f.m3.String() || fwd[1].GetId() != f.m4.String() {
		t.Fatalf("unexpected forward page: %+v", fwd)
	}

	// Sibling branch must never be exposed.
	for _, m := range msgs {
		if m.GetId() == f.sibling.String() {
			t.Fatal("sibling branch leaked into active branch")
		}
	}

	// A caller in another workspace cannot see the session.
	otherScope := db.Scope{UserID: &f.otherUser, WorkspaceID: &f.otherWS}
	otherClient := startHubControlClient(t, appPool, otherScope)
	if _, err := otherClient.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId: f.sessionID.String(),
		Limit:     10,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expected NotFound for cross-workspace ListMessages, got %v", err)
	}

	// The optional workspace_id must match the authenticated workspace.
	if _, err := client.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId:   f.sessionID.String(),
		WorkspaceId: f.otherWS.String(),
		Limit:       10,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("mismatched workspace_id error = %v, want PermissionDenied", err)
	}
	matched, err := client.ListMessages(ctx, connect.NewRequest(&hubv1.ListMessagesRequest{
		SessionId:   f.sessionID.String(),
		WorkspaceId: f.workspace.String(),
		Limit:       10,
	}))
	if err != nil {
		t.Fatalf("matching workspace_id ListMessages: %v", err)
	}
	if len(matched.Msg.GetMessages()) == 0 {
		t.Fatal("matching workspace_id returned no messages")
	}
}

func TestPushMessageBlocksReturnsPersistedIDsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	newMsgID := uuid.New()
	req := &hubv1.PushMessageBlocksRequest{
		SessionId:      f.sessionID.String(),
		IdempotencyKey: "hub-rpc-push-" + uuid.New().String(),
		FencingToken:   5,
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       newMsgID.String(),
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TOOL_USE,
			Content:         "run echo",
			PayloadJson:     `{"tool_name":"bash","arguments":{"command":"echo hi"}}`,
			ToolCallId:      "call_persist_1",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			ParentMessageId: f.m3.String(),
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}
	resp, err := client.PushMessageBlocks(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("PushMessageBlocks: %v", err)
	}
	persisted := resp.Msg.GetPersistedBlocks()
	if len(persisted) != 1 {
		t.Fatalf("persisted blocks = %d, want 1", len(persisted))
	}
	if persisted[0].GetBlockId() == "" || persisted[0].GetMessageId() != newMsgID.String() ||
		persisted[0].GetSeqIndex() != 0 || persisted[0].GetToolCallId() != "call_persist_1" || !persisted[0].GetIsFinal() {
		t.Fatalf("unexpected persisted block: %+v", persisted[0])
	}

	var dbID uuid.UUID
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id FROM message_blocks
			WHERE message_id = $1 AND seq_index = 0`, newMsgID,
		).Scan(&dbID)
	}); err != nil {
		t.Fatalf("load persisted block: %v", err)
	}
	if dbID.String() != persisted[0].GetBlockId() {
		t.Fatalf("persisted id %s != db id %s", persisted[0].GetBlockId(), dbID)
	}

	// Deduplicated replay must return the same persisted id, not a false success.
	replay, err := client.PushMessageBlocks(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("PushMessageBlocks replay: %v", err)
	}
	if !replay.Msg.GetDeduplicated() {
		t.Fatal("expected deduplicated replay")
	}
	if len(replay.Msg.GetPersistedBlocks()) != 1 || replay.Msg.GetPersistedBlocks()[0].GetBlockId() != persisted[0].GetBlockId() {
		t.Fatalf("replay persisted blocks = %+v", replay.Msg.GetPersistedBlocks())
	}
}

func TestReleaseWorktreeLeaseIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	// Wrong fencing token never clears the lease.
	resp, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:    f.sessionID.String(),
		WorktreeId:   f.worktreeID.String(),
		FencingToken: 4,
	}))
	if err != nil {
		t.Fatalf("ReleaseWorktreeLease wrong token: %v", err)
	}
	if resp.Msg.GetReleased() || resp.Msg.GetReason() != "fencing_token_mismatch" {
		t.Fatalf("unexpected wrong-token response: %+v", resp.Msg)
	}

	// Wrong session never clears the lease.
	resp, err = client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:    f.session2ID.String(),
		WorktreeId:   f.worktreeID.String(),
		FencingToken: 5,
	}))
	if err != nil {
		t.Fatalf("ReleaseWorktreeLease wrong session: %v", err)
	}
	if resp.Msg.GetReleased() || resp.Msg.GetReason() != "session_mismatch" {
		t.Fatalf("unexpected wrong-session response: %+v", resp.Msg)
	}
	var leaseSession *uuid.UUID
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT lease_session_id FROM worktrees WHERE id = $1`, f.worktreeID).Scan(&leaseSession)
	}); err != nil {
		t.Fatalf("read lease: %v", err)
	}
	if leaseSession == nil || *leaseSession != f.sessionID {
		t.Fatalf("lease unexpectedly cleared: %v", leaseSession)
	}

	// Matching session + token clears it.
	resp, err = client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:    f.sessionID.String(),
		WorktreeId:   f.worktreeID.String(),
		FencingToken: 5,
	}))
	if err != nil {
		t.Fatalf("ReleaseWorktreeLease: %v", err)
	}
	if !resp.Msg.GetReleased() || resp.Msg.GetReason() != "released" {
		t.Fatalf("unexpected release response: %+v", resp.Msg)
	}
	var (
		clearedDevice  *uuid.UUID
		clearedExpires *time.Time
	)
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT lease_session_id, lease_device_id, lease_expires_at
			FROM worktrees WHERE id = $1`, f.worktreeID,
		).Scan(&leaseSession, &clearedDevice, &clearedExpires)
	}); err != nil {
		t.Fatalf("read cleared lease: %v", err)
	}
	if clearedDevice != nil || clearedExpires != nil {
		t.Fatalf("lease device/expiry not cleared: %v %v", clearedDevice, clearedExpires)
	}
	if leaseSession != nil {
		t.Fatalf("lease_session_id not cleared: %v", leaseSession)
	}

	// Idempotent second release does not claim a false success.
	again, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:    f.sessionID.String(),
		WorktreeId:   f.worktreeID.String(),
		FencingToken: 5,
	}))
	if err != nil {
		t.Fatalf("ReleaseWorktreeLease replay: %v", err)
	}
	if again.Msg.GetReleased() || !again.Msg.GetAlreadyReleased() {
		t.Fatalf("unexpected idempotent replay response: %+v", again.Msg)
	}

	// Unknown worktree maps to NotFound.
	if _, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:    f.sessionID.String(),
		WorktreeId:   uuid.New().String(),
		FencingToken: 5,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expected NotFound for unknown worktree, got %v", err)
	}

}

func TestReleaseWorktreeLeaseHonorsIdempotencyKeyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	req := &hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:      f.sessionID.String(),
		WorktreeId:     f.worktreeID.String(),
		FencingToken:   5,
		IdempotencyKey: "release-wt-idem-1",
	}
	first, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("first ReleaseWorktreeLease: %v", err)
	}
	if !first.Msg.GetReleased() || first.Msg.GetReason() != "released" {
		t.Fatalf("first release = %+v, want released", first.Msg)
	}

	// Same key replays the recorded outcome instead of re-reading the now-empty
	// lease (which would report already_released).
	replay, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("replayed ReleaseWorktreeLease: %v", err)
	}
	if !replay.Msg.GetReleased() || replay.Msg.GetReason() != "released" {
		t.Fatalf("idempotent replay = %+v, want the cached released response", replay.Msg)
	}

	// A different key observes the true post-release state.
	again, err := client.ReleaseWorktreeLease(ctx, connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
		SessionId:      f.sessionID.String(),
		WorktreeId:     f.worktreeID.String(),
		FencingToken:   5,
		IdempotencyKey: "release-wt-idem-2",
	}))
	if err != nil {
		t.Fatalf("fresh-key ReleaseWorktreeLease: %v", err)
	}
	if again.Msg.GetReleased() || !again.Msg.GetAlreadyReleased() {
		t.Fatalf("fresh key release = %+v, want already_released", again.Msg)
	}
}

func TestReportDeviceEndpointsHonorsIdempotencyKeyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	req := &hubv1.ReportDeviceEndpointsRequest{
		ProtocolVersion:      "v-idem",
		SupportedBuiltinKeys: []string{"task_create", "session_start"},
		IdempotencyKey:       "report-endpoints-idem-1",
	}
	first, err := client.ReportDeviceEndpoints(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("first ReportDeviceEndpoints: %v", err)
	}
	if !first.Msg.GetUpdatedAt().IsValid() {
		t.Fatal("first ReportDeviceEndpoints returned no updated_at")
	}

	// A replayed key must return the recorded payload verbatim, even though a
	// fresh execution would stamp a new updated_at.
	time.Sleep(5 * time.Millisecond)
	replay, err := client.ReportDeviceEndpoints(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("replayed ReportDeviceEndpoints: %v", err)
	}
	if !replay.Msg.GetUpdatedAt().AsTime().Equal(first.Msg.GetUpdatedAt().AsTime()) {
		t.Fatalf("replay updated_at = %v, want cached %v", replay.Msg.GetUpdatedAt(), first.Msg.GetUpdatedAt())
	}

	// A new key executes normally and observes a later timestamp.
	time.Sleep(5 * time.Millisecond)
	next, err := client.ReportDeviceEndpoints(ctx, connect.NewRequest(&hubv1.ReportDeviceEndpointsRequest{
		ProtocolVersion:      "v-idem",
		SupportedBuiltinKeys: []string{"task_create", "session_start"},
		IdempotencyKey:       "report-endpoints-idem-2",
	}))
	if err != nil {
		t.Fatalf("fresh ReportDeviceEndpoints: %v", err)
	}
	if !next.Msg.GetUpdatedAt().AsTime().After(first.Msg.GetUpdatedAt().AsTime()) {
		t.Fatalf("fresh updated_at %v not after %v", next.Msg.GetUpdatedAt(), first.Msg.GetUpdatedAt())
	}
}
