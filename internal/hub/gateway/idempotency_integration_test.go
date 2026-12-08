package gateway

import (
	"context"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestPushMessageBlocksIdempotencyIntegration pins the concurrency contract of
// gateway idempotency against real PostgreSQL: concurrent same-key requests
// execute exactly once, a completed replay returns the recorded payload,
// fingerprint conflicts are rejected, and a failed attempt releases the claim.
func TestPushMessageBlocksIdempotencyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	// --- Concurrent same-key push executes once and both callers observe it. ---
	concurrentMsgID := uuid.New()
	concurrentReq := &hubv1.PushMessageBlocksRequest{
		SessionId:      f.sessionID.String(),
		IdempotencyKey: "hub-rpc-push-concurrent",
		FencingToken:   5,
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       concurrentMsgID.String(),
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:         "concurrent duplicate",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			ParentMessageId: f.m3.String(),
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}
	type pushOutcome struct {
		resp *connect.Response[hubv1.PushMessageBlocksResponse]
		err  error
	}
	results := make(chan pushOutcome, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.PushMessageBlocks(ctx, connect.NewRequest(concurrentReq))
			results <- pushOutcome{resp: resp, err: err}
		}()
	}
	wg.Wait()
	close(results)

	var blockID string
	deduplicated := 0
	for out := range results {
		if out.err != nil {
			t.Fatalf("concurrent same-key PushMessageBlocks: %v", out.err)
		}
		if got := out.resp.Msg.GetAcceptedCount(); got != 1 {
			t.Fatalf("accepted blocks = %d, want 1", got)
		}
		blocks := out.resp.Msg.GetPersistedBlocks()
		if len(blocks) != 1 {
			t.Fatalf("persisted blocks = %d, want 1", len(blocks))
		}
		if blockID == "" {
			blockID = blocks[0].GetBlockId()
		} else if blocks[0].GetBlockId() != blockID {
			t.Fatalf("concurrent same-key persisted block id diverged: %s != %s", blocks[0].GetBlockId(), blockID)
		}
		if out.resp.Msg.GetDeduplicated() {
			deduplicated++
		}
	}
	if deduplicated != 1 {
		t.Fatalf("deduplicated outcomes = %d, want exactly 1 winner + 1 replay", deduplicated)
	}

	var blockRows, messageRows int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM message_blocks WHERE message_id = $1`, concurrentMsgID).Scan(&blockRows); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = $1`, concurrentMsgID).Scan(&messageRows)
	}); err != nil {
		t.Fatalf("count concurrent push side effects: %v", err)
	}
	if blockRows != 1 || messageRows != 1 {
		t.Fatalf("concurrent same-key push persisted message=%d blocks=%d, want 1/1", messageRows, blockRows)
	}

	// --- Completed replay returns the recorded response. ---
	replay, err := client.PushMessageBlocks(ctx, connect.NewRequest(concurrentReq))
	if err != nil {
		t.Fatalf("PushMessageBlocks replay: %v", err)
	}
	if !replay.Msg.GetDeduplicated() || replay.Msg.GetAcceptedCount() != 1 ||
		len(replay.Msg.GetPersistedBlocks()) != 1 || replay.Msg.GetPersistedBlocks()[0].GetBlockId() != blockID {
		t.Fatalf("replay response = %+v, want deduplicated cached response with block %s", replay.Msg, blockID)
	}

	// --- Same key with a different fingerprint is a conflict. ---
	conflictReq := &hubv1.PushMessageBlocksRequest{
		SessionId:      f.sessionID.String(),
		IdempotencyKey: "hub-rpc-push-concurrent",
		FencingToken:   5,
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       concurrentMsgID.String(),
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:         "different payload",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			ParentMessageId: f.m3.String(),
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}
	if _, err := client.PushMessageBlocks(ctx, connect.NewRequest(conflictReq)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("reused key with different payload error = %v, want AlreadyExists", err)
	}

	// --- A failed attempt releases the claim so a retry can succeed. ---
	retryMsgID := uuid.New()
	failedReq := &hubv1.PushMessageBlocksRequest{
		SessionId:      f.sessionID.String(),
		IdempotencyKey: "hub-rpc-push-retry",
		FencingToken:   4, // stale fence fails after the claim is acquired
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       retryMsgID.String(),
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:         "retry after failure",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			ParentMessageId: f.m3.String(),
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}
	if _, err := client.PushMessageBlocks(ctx, connect.NewRequest(failedReq)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale fencing token error = %v, want FailedPrecondition", err)
	}
	var claims int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM hub_idempotency_keys WHERE workspace_id = $1 AND idempotency_key = $2`,
			f.workspace, "hub-rpc-push-retry").Scan(&claims)
	}); err != nil {
		t.Fatalf("count idempotency claim: %v", err)
	}
	if claims != 0 {
		t.Fatalf("failed request left %d durable idempotency claims, want 0", claims)
	}
	retryReq := &hubv1.PushMessageBlocksRequest{
		SessionId:      f.sessionID.String(),
		IdempotencyKey: "hub-rpc-push-retry",
		FencingToken:   5,
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       retryMsgID.String(),
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:         "retry after failure",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			ParentMessageId: f.m3.String(),
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}
	// The request fingerprint covers block content only, so the corrected fence
	// reuses the same key without tripping the conflict path.
	retried, err := client.PushMessageBlocks(ctx, connect.NewRequest(retryReq))
	if err != nil {
		t.Fatalf("retry after failed claim: %v", err)
	}
	if retried.Msg.GetAcceptedCount() != 1 || retried.Msg.GetDeduplicated() {
		t.Fatalf("retry after failed claim = %+v, want fresh execution", retried.Msg)
	}
}
