package delegation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestValidateDelegationDepth(t *testing.T) {
	for _, depth := range []int{1, 2, 5} {
		if err := ValidateDelegationDepth(depth); err != nil {
			t.Fatalf("depth %d rejected: %v", depth, err)
		}
	}
	for _, depth := range []int{0, -1, 6} {
		if err := ValidateDelegationDepth(depth); !errors.Is(err, ErrDelegationDepthExceeded) {
			t.Fatalf("depth %d: got %v, want ErrDelegationDepthExceeded", depth, err)
		}
	}
}

func TestValidateCallChainAcyclic(t *testing.T) {
	parent := uuid.New()
	a := uuid.New()
	b := uuid.New()

	if err := ValidateCallChain(parent, []uuid.UUID{a, b}); err != nil {
		t.Fatalf("valid chain rejected: %v", err)
	}
	if err := ValidateCallChain(parent, []uuid.UUID{a, a}); !errors.Is(err, ErrDelegationCallChainCycle) {
		t.Fatalf("duplicate: got %v", err)
	}
	if err := ValidateCallChain(parent, []uuid.UUID{a, parent}); !errors.Is(err, ErrDelegationCallChainCycle) {
		t.Fatalf("parent-in-chain: got %v", err)
	}
	if err := ValidateCallChain(parent, []uuid.UUID{uuid.Nil}); !errors.Is(err, ErrDelegationCallChainCycle) {
		t.Fatalf("nil element: got %v", err)
	}
}

func TestCanonicalCallChain(t *testing.T) {
	parent := uuid.New()
	ancestor := uuid.New()
	chain, err := CanonicalCallChain(parent, []uuid.UUID{ancestor})
	if err != nil {
		t.Fatal(err)
	}
	want := []uuid.UUID{ancestor, parent}
	if len(chain) != 2 || chain[0] != want[0] || chain[1] != want[1] {
		t.Fatalf("chain = %v, want %v", chain, want)
	}
	if !ClaimedCallChainMatches(nil, chain) {
		t.Fatal("empty claimed chain must be accepted")
	}
	if !ClaimedCallChainMatches(chain, chain) {
		t.Fatal("matching chain rejected")
	}
	if ClaimedCallChainMatches([]uuid.UUID{ancestor}, chain) {
		t.Fatal("prefix chain must be rejected")
	}
}

func TestDelegationTicketIssueVerify(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now().UTC()
	issuer, err := NewHMACTicketIssuer(key, "kid-1", WithHMACTicketIssuerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	claims := DelegationTicketClaims{
		RegisteredClaims: jwtRegisteredClaims(uuid.New(), uuid.New()),
		WorkspaceID:      uuid.NewString(),
		DelegationID:     uuid.NewString(),
		ParentSessionID:  uuid.NewString(),
		SourceDeviceID:   uuid.NewString(),
		TargetDeviceID:   uuid.NewString(),
		TargetAgentID:    uuid.NewString(),
		BudgetLimitUSD:   "1.000000",
		CallChain:        []string{uuid.NewString()},
		DelegationDepth:  1,
	}
	token, exp, err := issuer.Issue(claims, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.After(now) {
		t.Fatalf("exp %v not after now %v", exp, now)
	}
	got, err := issuer.Verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.DelegationID != claims.DelegationID || got.WorkspaceID != claims.WorkspaceID {
		t.Fatalf("claims mismatch: %+v", got)
	}

	expiredIssuer, _ := NewHMACTicketIssuer(key, "kid-1", WithHMACTicketIssuerClock(func() time.Time { return now.Add(2 * time.Minute) }))
	if _, err := expiredIssuer.Verify(token); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("expired ticket: got %v, want ErrDelegationTicketInvalid", err)
	}
}

func TestNormalizeHelpers(t *testing.T) {
	if mode, err := NormalizeCollaborationMode(""); err != nil || mode != "delegate" {
		t.Fatalf("empty mode = %q, %v", mode, err)
	}
	if _, err := NormalizeCollaborationMode("nope"); err == nil {
		t.Fatal("invalid mode accepted")
	}
	if err := detectCaseCollisions([]string{"src/A.go", "src/a.go"}); err == nil {
		t.Fatal("case collision not detected")
	}
	if err := detectCaseCollisions([]string{"src/A.go", "src/B.go"}); err != nil {
		t.Fatalf("false positive: %v", err)
	}
	if err := validateCommitSHA("abc1234"); err != nil {
		t.Fatalf("valid sha rejected: %v", err)
	}
	if err := validateCommitSHA("zzzzzzz"); err == nil {
		t.Fatal("invalid sha accepted")
	}
}

// ---------------------------------------------------------------------------
// DB integration (skips when DATABASE_URL is unset)
// ---------------------------------------------------------------------------

type delegationFixtures struct {
	userID       uuid.UUID
	workspaceID  uuid.UUID
	execDeviceID uuid.UUID
	roDeviceID   uuid.UUID
	providerID   uuid.UUID
	modelID      uuid.UUID
	sourceAgent  uuid.UUID
	targetAgent  uuid.UUID
	parentSess   uuid.UUID
}

func seedDelegationFixtures(t *testing.T, sysPool *pgxpool.Pool, maxConcurrent int) delegationFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := delegationFixtures{
		userID:       uuid.New(),
		workspaceID:  uuid.New(),
		execDeviceID: uuid.New(),
		roDeviceID:   uuid.New(),
		providerID:   uuid.New(),
		modelID:      uuid.New(),
		sourceAgent:  uuid.New(),
		targetAgent:  uuid.New(),
		parentSess:   uuid.New(),
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Delegation Owner', 'owner')`,
			f.userID, "deleg-"+f.userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode, max_concurrent_sessions)
			VALUES ($1, 'delegation-ws', $2, 'personal', 10)`,
			f.workspaceID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`,
			f.workspaceID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id, max_concurrent_sessions)
			VALUES ($1, $3, 'exec-node', 'server_node', $5, $6),
			       ($2, $4, 'ro-node', 'desktop', $5, 4)`,
			f.execDeviceID, f.roDeviceID,
			"fp-exec-"+f.execDeviceID.String(), "fp-ro-"+f.roDeviceID.String(),
			f.userID, maxConcurrent); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode)
			VALUES ($1, $3, 'execute'), ($2, $3, 'read_only')`,
			f.execDeviceID, f.roDeviceID, f.workspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.providerID, "prov-"+f.providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, 'm1', 'M1', 8192, 2048)`,
			f.modelID, f.providerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $3, 'source-agent', $4, false), ($2, $3, 'target-agent', $4, true)`,
			f.sourceAgent, f.targetAgent, f.workspaceID, f.modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, device_id, max_budget_usd, status, session_depth, call_chain)
			VALUES ($1, $2, $3, $4, 5.0000, 'active', 0, '{}')`,
			f.parentSess, f.workspaceID, f.sourceAgent, f.execDeviceID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed delegation fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, f.workspaceID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.execDeviceID, f.roDeviceID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
			return nil
		})
	})
	return f
}

func newTestDelegationService(t *testing.T, pool *pgxpool.Pool) (*DelegationService, *HMACTicketIssuer) {
	t.Helper()
	issuer, err := NewHMACTicketIssuer([]byte("0123456789abcdef0123456789abcdef"), "kid-test")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewDelegationService(pool, issuer, WithDelegationClock(time.Now))
	if err != nil {
		t.Fatal(err)
	}
	return svc, issuer
}

func issueReq(f delegationFixtures, deviceID uuid.UUID, budget string) *a2av1.IssueTicketRequest {
	return &a2av1.IssueTicketRequest{
		WorkspaceId:      f.workspaceID.String(),
		ParentSessionId:  f.parentSess.String(),
		TargetAgentId:    f.targetAgent.String(),
		TargetDeviceId:   deviceID.String(),
		BudgetLimitUsd:   budget,
		TimeoutSeconds:   600,
		DelegationDepth:  1,
		InputPayloadJson: `{"prompt":"do work"}`,
		BaseCommitSha:    "abc1234",
	}
}

func scopeCtx(f delegationFixtures) context.Context {
	user := f.userID
	ws := f.workspaceID
	return auth.WithScope(context.Background(), db.Scope{UserID: &user, WorkspaceID: &ws})
}

func TestDelegationIssueTicketAndCancelIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, issuer := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	resp, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	if resp.Msg.GetDelegationId() == "" || resp.Msg.GetTicket() == "" {
		t.Fatalf("missing ticket: %+v", resp.Msg)
	}
	if resp.Msg.GetReservedBudgetUsd() != "1.000000" {
		t.Fatalf("reserved = %q", resp.Msg.GetReservedBudgetUsd())
	}
	claims, err := issuer.Verify(resp.Msg.GetTicket())
	if err != nil {
		t.Fatalf("verify issued ticket: %v", err)
	}
	if claims.DelegationID != resp.Msg.GetDelegationId() || claims.WorkspaceID != f.workspaceID.String() {
		t.Fatalf("ticket claims mismatch: %+v", claims)
	}

	assertReserved := func(want string) {
		t.Helper()
		var reserved pgtype.Numeric
		if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT reserved_budget_usd FROM sessions WHERE id = $1`, f.parentSess).Scan(&reserved)
		}); err != nil {
			t.Fatalf("read reserved: %v", err)
		}
		got, err := numericString(reserved)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("reserved_budget_usd = %s, want %s", got, want)
		}
	}
	assertReserved("1.000000")

	// Over-budget reservation must fail atomically.
	if _, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "5.000000"))); err == nil {
		t.Fatal("expected budget reservation failure")
	}
	assertReserved("1.000000")

	// Cancel releases the reservation.
	cancelResp, err := svc.Cancel(ctx, connect.NewRequest(&a2av1.CancelRequest{
		DelegationId: resp.Msg.GetDelegationId(),
		Ticket:       resp.Msg.GetTicket(),
		WorkspaceId:  f.workspaceID.String(),
		Reason:       "user cancelled",
		Propagate:    true,
	}))
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !cancelResp.Msg.GetCancelled() || cancelResp.Msg.GetCancelledCount() != 1 {
		t.Fatalf("unexpected cancel response: %+v", cancelResp.Msg)
	}
	if cancelResp.Msg.GetReleasedBudgetUsd() != "1.000000" {
		t.Fatalf("released = %q", cancelResp.Msg.GetReleasedBudgetUsd())
	}
	assertReserved("0.000000")
}

func TestDelegationExecuteAccessAndConcurrencyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 1)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	// read_only device is rejected.
	if _, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.roDeviceID, "1.000000"))); err == nil {
		t.Fatal("expected read_only device to be rejected")
	}

	first, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("first IssueTicket: %v", err)
	}
	// max_concurrent_sessions=1, so the second active delegation is rejected.
	if _, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000"))); err == nil {
		t.Fatal("expected concurrency limit rejection")
	}

	// Complete the first delegation to free capacity and settle its budget.
	reg, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    first.Msg.GetDelegationId(),
		Ticket:          first.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "abc1234",
	}))
	if err != nil {
		t.Fatalf("RegisterReturnArtifact: %v", err)
	}
	if !reg.Msg.GetBudgetSettled() || reg.Msg.GetReleasedBudgetUsd() != "1.000000" {
		t.Fatalf("settlement = %+v, want released 1.000000", reg.Msg)
	}
	if reg.Msg.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED {
		t.Fatalf("status = %v, want COMPLETED", reg.Msg.GetStatus())
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")
	if _, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000"))); err != nil {
		t.Fatalf("IssueTicket after completion: %v", err)
	}
}

func TestDelegationHeartbeatClaimIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}

	hb, err := svc.Heartbeat(ctx, connect.NewRequest(&a2av1.HeartbeatRequest{
		DelegationId: issued.Msg.GetDelegationId(),
		Ticket:       issued.Msg.GetTicket(),
		WorkspaceId:  f.workspaceID.String(),
		LeaseOwnerId: "node-test",
		LeaseSeconds: 60,
	}))
	if err != nil {
		t.Fatalf("Heartbeat claim: %v", err)
	}
	if !hb.Msg.GetRenewed() || hb.Msg.GetClaimToken() == "" {
		t.Fatalf("claim heartbeat: %+v", hb.Msg)
	}
	if hb.Msg.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING {
		t.Fatalf("status = %v, want RUNNING", hb.Msg.GetStatus())
	}

	renew, err := svc.Heartbeat(ctx, connect.NewRequest(&a2av1.HeartbeatRequest{
		DelegationId: issued.Msg.GetDelegationId(),
		Ticket:       issued.Msg.GetTicket(),
		WorkspaceId:  f.workspaceID.String(),
		ClaimToken:   hb.Msg.GetClaimToken(),
		LeaseOwnerId: "node-test",
		LeaseSeconds: 60,
	}))
	if err != nil {
		t.Fatalf("Heartbeat renew: %v", err)
	}
	if !renew.Msg.GetRenewed() || renew.Msg.GetLeaseExpiresAt() == nil {
		t.Fatalf("renew heartbeat: %+v", renew.Msg)
	}
}

func TestDelegationHeartbeatRejectsInvalidLeaseSecondsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	for _, lease := range []int32{-1, 3601} {
		if _, err := svc.Heartbeat(ctx, connect.NewRequest(&a2av1.HeartbeatRequest{
			DelegationId: issued.Msg.GetDelegationId(),
			Ticket:       issued.Msg.GetTicket(),
			WorkspaceId:  f.workspaceID.String(),
			LeaseOwnerId: "node-test",
			LeaseSeconds: lease,
		})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("lease_seconds=%d error = %v, want InvalidArgument", lease, err)
		}
	}
	// An explicit 0 falls back to the service default; 3600 is the boundary.
	if _, err := svc.Heartbeat(ctx, connect.NewRequest(&a2av1.HeartbeatRequest{
		DelegationId: issued.Msg.GetDelegationId(),
		Ticket:       issued.Msg.GetTicket(),
		WorkspaceId:  f.workspaceID.String(),
		LeaseOwnerId: "node-test",
		LeaseSeconds: 3600,
	})); err != nil {
		t.Fatalf("boundary lease_seconds=3600: %v", err)
	}
}

func TestDelegationHeartbeatClaimRespectsDeadlineIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	delegationID := uuid.MustParse(issued.Msg.GetDelegationId())
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE agent_delegations SET deadline_at = now() - interval '1 minute' WHERE id = $1`, delegationID)
		return err
	}); err != nil {
		t.Fatalf("expire delegation deadline: %v", err)
	}

	hb, err := svc.Heartbeat(ctx, connect.NewRequest(&a2av1.HeartbeatRequest{
		DelegationId: issued.Msg.GetDelegationId(),
		Ticket:       issued.Msg.GetTicket(),
		WorkspaceId:  f.workspaceID.String(),
		LeaseOwnerId: "node-test",
		LeaseSeconds: 60,
	}))
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if hb.Msg.GetRenewed() {
		t.Fatalf("expired delegation claimed: %+v", hb.Msg)
	}
	if got := taskGraphScalar[string](t, sysPool, `SELECT status FROM agent_delegations WHERE id = $1`, delegationID); got != "dispatched" {
		t.Fatalf("status after expired claim = %q, want dispatched", got)
	}
	if got := taskGraphNullableUUID(t, sysPool, `SELECT claim_token FROM agent_delegations WHERE id = $1`, delegationID); got != nil {
		t.Fatalf("claim_token after expired claim = %v, want NULL", got)
	}

	// The SQL claim query itself must also refuse an expired deadline.
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.New(tx).DelegationClaim(ctx, db.DelegationClaimParams{
			ID:           uuidToPG(delegationID),
			ClaimToken:   uuidToPG(uuid.New()),
			LeaseOwnerID: "node-test",
			LeaseSeconds: 60,
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("DelegationClaim expired deadline error = %v, want ErrNoRows", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A service clock past the deadline must block the first claim as well.
	f2 := seedDelegationFixtures(t, sysPool, 4)
	svcFuture, err := NewDelegationService(appPool, svc.TicketIssuer(), WithDelegationClock(func() time.Time {
		return time.Now().Add(30 * time.Minute)
	}))
	if err != nil {
		t.Fatal(err)
	}
	issued2, err := svc.IssueTicket(scopeCtx(f2), connect.NewRequest(issueReq(f2, f2.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket second fixture: %v", err)
	}
	hb2, err := svcFuture.Heartbeat(scopeCtx(f2), connect.NewRequest(&a2av1.HeartbeatRequest{
		DelegationId: issued2.Msg.GetDelegationId(),
		Ticket:       issued2.Msg.GetTicket(),
		WorkspaceId:  f2.workspaceID.String(),
		LeaseOwnerId: "node-test",
		LeaseSeconds: 60,
	}))
	if err != nil {
		t.Fatalf("Heartbeat with future clock: %v", err)
	}
	if hb2.Msg.GetRenewed() || hb2.Msg.GetReason() != "deadline_exceeded" {
		t.Fatalf("future clock heartbeat = %+v, want deadline_exceeded", hb2.Msg)
	}
}

func TestDelegationIssueTicketConcurrentDeviceLimitIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 1)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	// A second parent session avoids serializing both issues on the same parent row,
	// so only the device row lock can enforce max_concurrent_sessions atomically.
	secondParent := uuid.New()
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, device_id, max_budget_usd, status, session_depth, call_chain)
			VALUES ($1, $2, $3, $4, 5.0000, 'active', 0, '{}')`,
			secondParent, f.workspaceID, f.sourceAgent, f.execDeviceID)
		return err
	}); err != nil {
		t.Fatalf("insert second parent session: %v", err)
	}

	reqA := issueReq(f, f.execDeviceID, "1.000000")
	reqB := issueReq(f, f.execDeviceID, "1.000000")
	reqB.ParentSessionId = secondParent.String()
	reqs := []*a2av1.IssueTicketRequest{reqA, reqB}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range reqs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.IssueTicket(ctx, connect.NewRequest(reqs[i]))
		}(i)
	}
	wg.Wait()

	succeeded, limited := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case connect.CodeOf(err) == connect.CodeResourceExhausted:
			limited++
		default:
			t.Fatalf("unexpected IssueTicket error: %v", err)
		}
	}
	if succeeded != 1 || limited != 1 {
		t.Fatalf("concurrent IssueTicket succeeded=%d limited=%d, want 1/1", succeeded, limited)
	}
	if got := taskGraphScalar[int](t, sysPool, `
		SELECT count(*)::int FROM agent_delegations
		WHERE target_device_id = $1 AND status IN ('pending', 'dispatched', 'running', 'waiting_approval')`,
		f.execDeviceID); got != 1 {
		t.Fatalf("active delegations for device = %d, want 1", got)
	}
}

func TestDelegationReturnArtifactConflictIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}

	reg, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "deadbee",
		CaseCollisions:  []string{"src/A.go", "src/a.go"},
		NormalizedLf:    true,
	}))
	if err != nil {
		t.Fatalf("RegisterReturnArtifact: %v", err)
	}
	if reg.Msg.GetMergeStatus() != a2av1.MergeStatus_MERGE_STATUS_CONFLICT {
		t.Fatalf("merge_status = %v, want conflict", reg.Msg.GetMergeStatus())
	}
	if reg.Msg.GetBudgetSettled() || reg.Msg.GetReleasedBudgetUsd() != "0.000000" {
		t.Fatalf("conflict must hold budget: %+v", reg.Msg)
	}
	if reg.Msg.GetReturnCommitSha() != "deadbee" {
		t.Fatalf("return_commit_sha = %q", reg.Msg.GetReturnCommitSha())
	}
	assertSessionReserved(t, sysPool, f.parentSess, "1.000000")

	var meta []byte
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT output_payload -> '_a2a_return'
			FROM agent_delegations
			WHERE id = $1`, issued.Msg.GetDelegationId()).Scan(&meta)
	}); err != nil {
		t.Fatalf("read return metadata: %v", err)
	}
	if !strings.Contains(string(meta), "normalized_lf") || !strings.Contains(string(meta), "src/A.go") {
		t.Fatalf("return normalization metadata missing: %s", meta)
	}

	// Resolving the conflict releases the reservation exactly once.
	resolved, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_MERGED,
		ReturnCommitSha: "deadbee",
	}))
	if err != nil {
		t.Fatalf("resolved RegisterReturnArtifact: %v", err)
	}
	if resolved.Msg.GetMergeStatus() != a2av1.MergeStatus_MERGE_STATUS_APPLIED {
		t.Fatalf("resolved merge_status = %v, want applied", resolved.Msg.GetMergeStatus())
	}
	if !resolved.Msg.GetBudgetSettled() || resolved.Msg.GetReleasedBudgetUsd() != "1.000000" {
		t.Fatalf("resolved settlement = %+v", resolved.Msg)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")
}

func TestDelegationRegisterReturnArtifactIdempotentIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	req := &a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "abc1234",
		IdempotencyKey:  "return-idem-1",
	}
	first, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("first RegisterReturnArtifact: %v", err)
	}
	if !first.Msg.GetBudgetSettled() || first.Msg.GetReleasedBudgetUsd() != "1.000000" {
		t.Fatalf("first settlement = %+v", first.Msg)
	}

	// A retry with a refreshed ticket must replay the same settlement.
	replay, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "abc1234",
		IdempotencyKey:  "return-idem-1",
	}))
	if err != nil {
		t.Fatalf("replayed RegisterReturnArtifact: %v", err)
	}
	if replay.Msg.GetDelegationId() != first.Msg.GetDelegationId() ||
		replay.Msg.GetReleasedBudgetUsd() != first.Msg.GetReleasedBudgetUsd() {
		t.Fatalf("replay = %+v, want %+v", replay.Msg, first.Msg)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")

	// Reusing the key with a different payload is a conflict, not a second
	// settlement.
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "cafebabe",
		IdempotencyKey:  "return-idem-1",
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("changed idempotent request error = %v, want AlreadyExists", err)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")
}

func TestDelegationRegisterReturnArtifactConcurrentSettlementIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}

	var wg sync.WaitGroup
	released := make([]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
				DelegationId:    issued.Msg.GetDelegationId(),
				Ticket:          issued.Msg.GetTicket(),
				WorkspaceId:     f.workspaceID.String(),
				MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
				ReturnCommitSha: "abc1234",
				IdempotencyKey:  fmt.Sprintf("return-concurrent-%d", i),
			}))
			errs[i] = err
			if err == nil {
				released[i] = resp.Msg.GetReleasedBudgetUsd()
			}
		}(i)
	}
	wg.Wait()

	total := 0.0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("RegisterReturnArtifact %d: %v", i, err)
		}
		parsed, err := strconv.ParseFloat(released[i], 64)
		if err != nil {
			t.Fatalf("parse released %q: %v", released[i], err)
		}
		total += parsed
	}
	if math.Abs(total-1.0) > 1e-9 {
		t.Fatalf("total released = %f, want 1.0", total)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")
}

func TestDelegationRegisterReturnArtifactRejectsForgedTicketIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, issuer := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	claims, err := issuer.Verify(issued.Msg.GetTicket())
	if err != nil {
		t.Fatal(err)
	}

	forgedJTI := *claims
	forgedJTI.ID = uuid.NewString()
	forgedJTITicket, _, err := issuer.Issue(forgedJTI, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          forgedJTITicket,
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "abc1234",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("forged jti error = %v, want PermissionDenied", err)
	}

	forgedDevice := *claims
	forgedDevice.TargetDeviceID = uuid.NewString()
	forgedDeviceTicket, _, err := issuer.Issue(forgedDevice, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          forgedDeviceTicket,
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "abc1234",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("forged device error = %v, want PermissionDenied", err)
	}

	missing := uuid.NewString()
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:            issued.Msg.GetDelegationId(),
		Ticket:                  issued.Msg.GetTicket(),
		WorkspaceId:             f.workspaceID.String(),
		MergeStatus:             a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha:         "abc1234",
		ReturnPatchAttachmentId: &missing,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing attachment error = %v, want NotFound", err)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "1.000000")
}

func TestDelegationCancelReleasesConflictHeldBudgetIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_CONFLICT,
		ReturnCommitSha: "deadbee",
	})); err != nil {
		t.Fatalf("RegisterReturnArtifact conflict: %v", err)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "1.000000")

	cancelResp, err := svc.Cancel(ctx, connect.NewRequest(&a2av1.CancelRequest{
		DelegationId: issued.Msg.GetDelegationId(),
		Ticket:       issued.Msg.GetTicket(),
		WorkspaceId:  f.workspaceID.String(),
		Reason:       "resolve conflict by cancelling",
	}))
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !cancelResp.Msg.GetCancelled() || cancelResp.Msg.GetReleasedBudgetUsd() != "1.000000" {
		t.Fatalf("cancel response = %+v", cancelResp.Msg)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")

	// A cancelled delegation cannot be revived by a late artifact.
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:    issued.Msg.GetDelegationId(),
		Ticket:          issued.Msg.GetTicket(),
		WorkspaceId:     f.workspaceID.String(),
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_APPLIED,
		ReturnCommitSha: "deadbee",
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("late artifact error = %v, want FailedPrecondition", err)
	}
}

func TestDelegationTimeoutConvergeReleasesBudgetIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	delegationID := uuid.MustParse(issued.Msg.GetDelegationId())
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE agent_delegations
			SET deadline_at = now() - interval '1 minute',
			    lease_expires_at = now() - interval '1 minute'
			WHERE id = $1`, delegationID)
		return err
	}); err != nil {
		t.Fatalf("expire delegation: %v", err)
	}

	converged, err := svc.ConvergeLifecycle(context.Background(), 10)
	if err != nil {
		t.Fatalf("ConvergeLifecycle: %v", err)
	}
	found := false
	for _, result := range converged {
		if result.DelegationID != delegationID {
			continue
		}
		found = true
		if result.NewStatus != "timed_out" {
			t.Fatalf("new status = %q, want timed_out", result.NewStatus)
		}
		if result.ReleasedBudget.String() != "1.000000" {
			t.Fatalf("released = %s, want 1.000000", result.ReleasedBudget)
		}
	}
	if !found {
		t.Fatalf("delegation %s not converged: %+v", delegationID, converged)
	}
	assertSessionReserved(t, sysPool, f.parentSess, "0.000000")
}

func assertSessionReserved(t *testing.T, sysPool *pgxpool.Pool, sessionID uuid.UUID, want string) {
	t.Helper()
	var reserved pgtype.Numeric
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT reserved_budget_usd FROM sessions WHERE id = $1`, sessionID).Scan(&reserved)
	}); err != nil {
		t.Fatalf("read reserved budget: %v", err)
	}
	got, err := numericString(reserved)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("reserved_budget_usd = %s, want %s", got, want)
	}
}

func numericString(n pgtype.Numeric) (string, error) {
	amt, err := protocol.FromPGNumeric(n)
	if err != nil {
		return "", err
	}
	return amt.String(), nil
}

func TestDelegationIssueTicketIdempotencyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	req := issueReq(f, f.execDeviceID, "1.000000")
	req.IdempotencyKey = "deleg-idem-1"
	first, err := svc.IssueTicket(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("first IssueTicket: %v", err)
	}
	second, err := svc.IssueTicket(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("replayed IssueTicket: %v", err)
	}
	if first.Msg.GetDelegationId() != second.Msg.GetDelegationId() || first.Msg.GetTicket() != second.Msg.GetTicket() {
		t.Fatalf("idempotent replay returned a different delegation/ticket")
	}

	var reserved, active int64
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var reservedNumeric pgtype.Numeric
		if err := tx.QueryRow(ctx, `SELECT reserved_budget_usd FROM sessions WHERE id = $1`, f.parentSess).Scan(&reservedNumeric); err != nil {
			return err
		}
		got, err := numericString(reservedNumeric)
		if err != nil {
			return err
		}
		reserved, _ = strconv.ParseInt(strings.ReplaceAll(got, ".", ""), 10, 64)
		return tx.QueryRow(ctx, `SELECT count(*) FROM agent_delegations WHERE parent_session_id = $1`, f.parentSess).Scan(&active)
	}); err != nil {
		t.Fatalf("inspect idempotent issue: %v", err)
	}
	if reserved != 1000000 {
		t.Fatalf("reserved budget after replay = %d, want 1000000", reserved)
	}
	if active != 1 {
		t.Fatalf("delegations after replay = %d, want 1", active)
	}

	// Same key with a different payload is a conflict, not a second delegation.
	changed := issueReq(f, f.execDeviceID, "2.000000")
	changed.IdempotencyKey = req.IdempotencyKey
	if _, err := svc.IssueTicket(ctx, connect.NewRequest(changed)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("changed idempotent request error = %v, want AlreadyExists", err)
	}
}

func TestDelegationCancelRejectsForgedJTIAndReleasesOnceIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 4)
	svc, issuer := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	issued, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, "1.000000")))
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	claims, err := issuer.Verify(issued.Msg.GetTicket())
	if err != nil {
		t.Fatal(err)
	}
	// Same delegation/target but a different jti must not authorize Cancel.
	forged := *claims
	forged.ID = uuid.NewString()
	forgedTicket, _, err := issuer.Issue(forged, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Cancel(ctx, connect.NewRequest(&a2av1.CancelRequest{
		DelegationId: issued.Msg.GetDelegationId(),
		Ticket:       forgedTicket,
		WorkspaceId:  f.workspaceID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("forged jti cancel error = %v, want PermissionDenied", err)
	}

	// Concurrent cancels must release the reservation exactly once.
	var wg sync.WaitGroup
	released := make([]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := svc.Cancel(ctx, connect.NewRequest(&a2av1.CancelRequest{
				DelegationId: issued.Msg.GetDelegationId(),
				Ticket:       issued.Msg.GetTicket(),
				WorkspaceId:  f.workspaceID.String(),
				Propagate:    true,
			}))
			errs[i] = err
			if err == nil {
				released[i] = resp.Msg.GetReleasedBudgetUsd()
			}
		}(i)
	}
	wg.Wait()

	var reserved pgtype.Numeric
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT reserved_budget_usd FROM sessions WHERE id = $1`, f.parentSess).Scan(&reserved)
	}); err != nil {
		t.Fatalf("read reserved: %v", err)
	}
	got, err := numericString(reserved)
	if err != nil {
		t.Fatal(err)
	}
	if got != "0.000000" {
		t.Fatalf("reserved after concurrent cancels = %s, want 0.000000", got)
	}
	total := 0.0
	for i, v := range released {
		if errs[i] != nil {
			t.Fatalf("cancel %d failed: %v", i, errs[i])
		}
		if v == "" {
			continue
		}
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("parse released %q: %v", v, err)
		}
		total += parsed
	}
	if math.Abs(total-1.0) > 1e-9 {
		t.Fatalf("total released = %f, want 1.0", total)
	}
}

func TestDelegationIssueTicketDisabledWithoutKeyIntegration(t *testing.T) {
	_, appPool := db.OpenTestPools(t)
	svc, err := NewDelegationService(appPool, nil, WithDelegationClock(time.Now))
	if err != nil {
		t.Fatalf("NewDelegationService(nil issuer): %v", err)
	}
	_, err = svc.IssueTicket(context.Background(), connect.NewRequest(&a2av1.IssueTicketRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("disabled issuance error = %v, want FailedPrecondition", err)
	}
}

func taskGraphScalar[T any](t *testing.T, sysPool *pgxpool.Pool, query string, args ...any) T {
	t.Helper()
	var out T
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&out)
	}); err != nil {
		t.Fatalf("scalar query: %v", err)
	}
	return out
}

func taskGraphNullableUUID(t *testing.T, sysPool *pgxpool.Pool, query string, args ...any) *uuid.UUID {
	t.Helper()
	var pgID pgtype.UUID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&pgID)
	}); err != nil {
		t.Fatalf("nullable uuid query: %v", err)
	}
	if !pgID.Valid {
		return nil
	}
	id := uuid.UUID(pgID.Bytes)
	return &id
}
