package approval_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/devcxl/agent-mesh/internal/testhub"
	"sync"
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
)

// stepClock is a manually advanced clock so idempotency expiry is deterministic.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// seedApprovalBlocks inserts n tool_use blocks under a new message in sessionID
// (tool_approvals.message_block_id is UNIQUE, so each scenario needs its own).
func seedApprovalBlocks(t *testing.T, sysPool *pgxpool.Pool, sessionID uuid.UUID, n int) []uuid.UUID {
	t.Helper()
	ctx := context.Background()
	messageID := uuid.New()
	blocks := make([]uuid.UUID, n)
	for i := range blocks {
		blocks[i] = uuid.New()
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, role) VALUES ($1, $2, 'assistant')`, messageID, sessionID); err != nil {
			return err
		}
		for i, blockID := range blocks {
			if _, err := tx.Exec(ctx, `INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_call_id, payload)
				VALUES ($1, $2, $3, 'tool_use', $4,
				        '{"tool_name":"bash","arguments":{"command":"echo idem"}}')`,
				blockID, messageID, i, fmt.Sprintf("idem-call-%d", i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed approval blocks: %v", err)
	}
	return blocks
}

func createApprovalWithKey(t *testing.T, svc *approval.Service, ctx context.Context, wsID, sessionID, blockID, checkpointID uuid.UUID, treeSHA, key string) *hubv1.CreateApprovalBatchResponse {
	t.Helper()
	resp, err := svc.CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessionID.String(),
		CheckpointId:         checkpointID.String(),
		ExpectedGitTreeSha:   treeSHA,
		ExpectedFencingToken: 7,
		TtlSeconds:           300,
		IdempotencyKey:       key,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        blockID.String(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"echo idem"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch(%q): %v", key, err)
	}
	if got := len(resp.Msg.GetApprovals()); got != 1 {
		t.Fatalf("CreateApprovalBatch(%q) approvals = %d, want 1", key, got)
	}
	return resp.Msg
}

func resolveWithKey(ctx context.Context, svc *approval.Service, wsID, approvalID uuid.UUID, decision hubv1.ApprovalDecision, key string) (*hubv1.ResolveApprovalResponse, error) {
	resp, err := svc.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:    wsID.String(),
		ApprovalId:     approvalID.String(),
		Decision:       decision,
		IdempotencyKey: key,
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// TestApprovalIdempotencyIntegration pins the acquire/complete contract of the
// approval RPCs against real PostgreSQL + RLS: first use executes, replay
// returns the recorded response without side effects, conflicts are rejected,
// concurrent same-key calls decide exactly once, expiry reclaims and failures
// release the claim.
func TestApprovalIdempotencyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := testhub.SeedApprovalFixtures(t, sysPool)

	clock := &stepClock{t: time.Now().UTC()}
	wakeup := &recordingWakeupPublisher{}
	svc, err := approval.NewService(approval.ServiceConfig{
		Pool:            appPool,
		WakeupPublisher: wakeup,
		Now:             clock.Now,
		IdempotencyTTL:  time.Minute,
	})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}

	ctx := context.Background()
	bobWsA := auth.WithScope(ctx, db.Scope{UserID: &f.BobID, WorkspaceID: &f.WsAID})
	blocks := seedApprovalBlocks(t, sysPool, f.SessAID, 7)

	keyStatus := func(t *testing.T, key string) string {
		t.Helper()
		var status string
		if err := sysPool.QueryRow(ctx, `
			SELECT status FROM hub_idempotency_keys WHERE workspace_id = $1 AND idempotency_key = $2`,
			f.WsAID, key).Scan(&status); err != nil {
			t.Fatalf("read idempotency key %q: %v", key, err)
		}
		return status
	}
	keyExists := func(t *testing.T, key string) bool {
		t.Helper()
		var n int
		if err := sysPool.QueryRow(ctx, `
			SELECT count(*) FROM hub_idempotency_keys WHERE workspace_id = $1 AND idempotency_key = $2`,
			f.WsAID, key).Scan(&n); err != nil {
			t.Fatalf("count idempotency key %q: %v", key, err)
		}
		return n > 0
	}

	// --- CreateApprovalBatch: first use executes, replay is byte-identical. ---
	created := createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[0], f.CpAID, "abc123tree", "idem-create")
	if got := keyStatus(t, "idem-create"); got != "completed" {
		t.Fatalf("create key status = %q, want completed", got)
	}
	replayedCreate := createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[0], f.CpAID, "abc123tree", "idem-create")
	if replayedCreate.GetApprovalBatchId() != created.GetApprovalBatchId() ||
		replayedCreate.GetApprovals()[0].GetId() != created.GetApprovals()[0].GetId() {
		t.Fatalf("create replay diverged: first=%s/%s replay=%s/%s",
			created.GetApprovalBatchId(), created.GetApprovals()[0].GetId(),
			replayedCreate.GetApprovalBatchId(), replayedCreate.GetApprovals()[0].GetId())
	}
	var createdApprovals int
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM tool_approvals WHERE approval_batch_id = $1`,
		created.GetApprovalBatchId()).Scan(&createdApprovals); err != nil {
		t.Fatalf("count created approvals: %v", err)
	}
	if createdApprovals != 1 {
		t.Fatalf("create replay persisted %d approvals, want 1", createdApprovals)
	}

	// --- ResolveApproval: first use executes; replay returns the same decision. ---
	approval0 := uuid.MustParse(created.GetApprovals()[0].GetId())
	first, err := resolveWithKey(bobWsA, svc, f.WsAID, approval0, hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-replay")
	if err != nil {
		t.Fatalf("first ResolveApproval with key: %v", err)
	}
	if !first.GetWonCas() || first.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED || first.GetApproval().GetDecidedAt() == nil {
		t.Fatalf("first resolve response = %+v, want won CAS + APPROVED + decided_at", first)
	}
	if got := len(wakeup.Events()); got != 1 {
		t.Fatalf("wakeup events after first resolve = %d, want 1", got)
	}
	if got := keyStatus(t, "idem-resolve-replay"); got != "completed" {
		t.Fatalf("resolve key status = %q, want completed", got)
	}

	replay, err := resolveWithKey(bobWsA, svc, f.WsAID, approval0, hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-replay")
	if err != nil {
		t.Fatalf("replayed ResolveApproval: %v", err)
	}
	if !replay.GetWonCas() || replay.GetApproval().GetStatus() != first.GetApproval().GetStatus() ||
		!replay.GetApproval().GetDecidedAt().AsTime().Equal(first.GetApproval().GetDecidedAt().AsTime()) {
		t.Fatalf("replay diverged: first=%+v replay=%+v", first, replay)
	}
	if got := len(wakeup.Events()); got != 2 {
		t.Fatalf("reliable wakeup replay: events=%d, want 2 (original + retry)", got)
	}

	// --- Same key + different request hash is a conflict. ---
	conflictApproval := createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[1], f.CpAID, "abc123tree", "idem-create-conflict").GetApprovals()[0].GetId()
	if _, err := resolveWithKey(bobWsA, svc, f.WsAID, uuid.MustParse(conflictApproval),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-conflict"); err != nil {
		t.Fatalf("resolve before conflict: %v", err)
	}
	_, err = resolveWithKey(bobWsA, svc, f.WsAID, uuid.MustParse(conflictApproval),
		hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED, "idem-resolve-conflict")
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("reused key with different payload error = %v, want AlreadyExists", err)
	}

	// --- Concurrent same-key requests: exactly one decision, both observe it. ---
	concurrentApproval := uuid.MustParse(
		createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[2], f.CpAID, "abc123tree", "idem-create-concurrent").GetApprovals()[0].GetId())
	before := len(wakeup.Events())
	type outcome struct {
		resp *hubv1.ResolveApprovalResponse
		err  error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := resolveWithKey(bobWsA, svc, f.WsAID, concurrentApproval,
				hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-concurrent")
			results <- outcome{resp: resp, err: err}
		}()
	}
	wg.Wait()
	close(results)

	var decidedAt time.Time
	for out := range results {
		if out.err != nil {
			t.Fatalf("concurrent same-key resolve: %v", out.err)
		}
		got := out.resp.GetApproval()
		if got.GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
			t.Fatalf("concurrent same-key status = %v, want APPROVED", got.GetStatus())
		}
		at := got.GetDecidedAt().AsTime()
		if decidedAt.IsZero() {
			decidedAt = at
		} else if !at.Equal(decidedAt) {
			t.Fatalf("concurrent same-key decided_at diverged: %s != %s", at, decidedAt)
		}
	}
	// Both callers may deliver the wakeup (at-least-once): one wins the CAS and
	// the other is a reliable idempotency replay. Consumers must dedupe by batch.
	if got := len(wakeup.Events()) - before; got != 2 {
		t.Fatalf("concurrent same-key wakeups = %d, want 2 (winner + reliable replay)", got)
	}

	// --- Expiry reclaims the key for a new request. ---
	expiryFirst := uuid.MustParse(
		createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[3], f.CpAID, "abc123tree", "idem-create-expiry-a").GetApprovals()[0].GetId())
	if _, err := resolveWithKey(bobWsA, svc, f.WsAID, expiryFirst,
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-expiry"); err != nil {
		t.Fatalf("resolve before expiry: %v", err)
	}
	expirySecond := uuid.MustParse(
		createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[4], f.CpAID, "abc123tree", "idem-create-expiry-b").GetApprovals()[0].GetId())
	clock.Advance(2 * time.Minute)
	reclaimed, err := resolveWithKey(bobWsA, svc, f.WsAID, expirySecond,
		hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED, "idem-resolve-expiry")
	if err != nil {
		t.Fatalf("resolve after key expiry: %v", err)
	}
	if !reclaimed.GetWonCas() || reclaimed.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED {
		t.Fatalf("expired key was not reclaimed: %+v", reclaimed)
	}

	// --- Failed requests release the claim so a retry can succeed. ---
	if _, err := resolveWithKey(bobWsA, svc, f.WsAID, uuid.New(),
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-retry"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("resolve unknown approval error = %v, want NotFound", err)
	}
	if keyExists(t, "idem-resolve-retry") {
		t.Fatal("failed request left a durable idempotency claim")
	}
	retryApproval := uuid.MustParse(
		createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[5], f.CpAID, "abc123tree", "idem-create-retry").GetApprovals()[0].GetId())
	retried, err := resolveWithKey(bobWsA, svc, f.WsAID, retryApproval,
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-retry")
	if err != nil {
		t.Fatalf("retry after failed claim: %v", err)
	}
	if !retried.GetWonCas() {
		t.Fatalf("retry after failed claim did not execute: %+v", retried)
	}

	// --- An observed committed in-progress claim yields a bounded Aborted. ---
	inProgressApproval := uuid.MustParse(
		createApprovalWithKey(t, svc, bobWsA, f.WsAID, f.SessAID, blocks[6], f.CpAID, "abc123tree", "idem-create-in-progress").GetApprovals()[0].GetId())
	inProgressHash := resolveRequestHash(f.WsAID, inProgressApproval, "approved", "", "")
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO hub_idempotency_keys
			(workspace_id, idempotency_key, operation, request_hash, status, expires_at)
			VALUES ($1, 'idem-resolve-in-progress', 'approval.ResolveApproval', $2, 'in_progress', $3)`,
			f.WsAID, inProgressHash, clock.Now().Add(time.Hour))
		return err
	}); err != nil {
		t.Fatalf("seed in-progress claim: %v", err)
	}
	if _, err := resolveWithKey(bobWsA, svc, f.WsAID, inProgressApproval,
		hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, "idem-resolve-in-progress"); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("in-progress claim error = %v, want Aborted", err)
	}
	if keyStatus(t, "idem-resolve-in-progress") != "in_progress" {
		t.Fatal("aborted request mutated the in-progress claim")
	}
}

// resolveRequestHash mirrors approval.Service's ResolveApproval fingerprint.
func resolveRequestHash(wsID, approvalID uuid.UUID, targetStatus, modifiedArgs, note string) string {
	h := sha256.New()
	for _, part := range []string{"ResolveApproval", wsID.String(), approvalID.String(), targetStatus, modifiedArgs, note} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
