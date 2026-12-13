package admin_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/admin"
)

func TestListUsageSnapshotsHistoryRBACAndPagination(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var prevStart, prevEnd time.Time
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT date_trunc('month', now()) - interval '1 month',
			       date_trunc('month', now())`).Scan(&prevStart, &prevEnd)
	}); err != nil {
		t.Fatalf("resolve previous month: %v", err)
	}
	olderStart, olderEnd := prevStart.AddDate(0, -1, 0), prevStart

	prevSession := uuid.New()
	prevMessage := uuid.New()
	lateMessage := uuid.New()
	unsettledMessage := uuid.New()
	delegation := uuid.New()
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, created_at, updated_at
			) VALUES ($1, $2, $3, 'snapshot history', 5.000000, 4.250000, 0.500000,
				'completed', $4, $4)`,
			prevSession, f.ws, f.agentID, prevStart.Add(time.Hour)); err != nil {
			return err
		}
		for _, message := range []struct {
			id      uuid.UUID
			cost    string
			settled *time.Time
		}{
			{prevMessage, "3.250000", timePtr(prevStart.Add(2 * time.Hour))},
			// Created inside the closed period, settled later. The snapshot
			// attributes message cost by created_at, matching the live admin
			// aggregation, and still records it.
			{lateMessage, "0.500000", timePtr(prevEnd.Add(time.Hour))},
			{unsettledMessage, "9.000000", nil},
		} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO messages (
					id, session_id, device_id, model_id, role, status, token_usage,
					cost_usd, created_at, settled_at
				) VALUES ($1, $2, $3, $4, 'assistant', 'completed',
					jsonb_build_object('input', 100, 'output', 50), $5, $6, $7)`,
				message.id, prevSession, f.deviceGranted, f.modelID, message.cost,
				prevStart.Add(2*time.Hour), message.settled); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agent_delegations (
				id, workspace_id, parent_session_id, source_agent_id, source_device_id,
				target_agent_id, target_device_id, budget_limit_usd, spent_usd,
				reserved_budget_usd, status, created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $4, $5, 1.000000, 0.300000, 0.050000,
				'completed', $6, $6)`,
			delegation, f.ws, prevSession, f.agentID, f.deviceGranted, prevStart.Add(3*time.Hour)); err != nil {
			return err
		}
		// Capture twice to prove the unique period key is idempotent.
		for i := 0; i < 2; i++ {
			if err := tx.QueryRow(ctx, `
				SELECT usage_period_snapshot_capture($1, 'budget_period', $2, $3, 3.750000)`,
				f.ws, prevStart, prevEnd).Scan(new(uuid.UUID)); err != nil {
				return err
			}
		}
		// A second, older snapshot exercises ordering and pagination.
		return tx.QueryRow(ctx, `
			SELECT usage_period_snapshot_capture($1, 'budget_period', $2, $3, 0.000000)`,
			f.ws, olderStart, olderEnd).Scan(new(uuid.UUID))
	}); err != nil {
		t.Fatalf("seed usage snapshots: %v", err)
	}

	// Members and viewers can read; a non-member of the target workspace cannot.
	list, err := f.adminSvc.ListUsageSnapshots(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: f.ws.String(),
		Limit:       1,
	}))
	if err != nil {
		t.Fatalf("ListUsageSnapshots as member: %v", err)
	}
	if list.Msg.GetTotalCount() != 2 || len(list.Msg.GetSnapshots()) != 1 {
		t.Fatalf("snapshots total=%d len=%d, want 2/1", list.Msg.GetTotalCount(), len(list.Msg.GetSnapshots()))
	}
	got := list.Msg.GetSnapshots()[0]
	if got.GetPeriodKind() != adminv1.UsagePeriodKind_USAGE_PERIOD_KIND_BUDGET_PERIOD {
		t.Fatalf("period kind = %v", got.GetPeriodKind())
	}
	if !got.GetPeriodStart().AsTime().Equal(prevStart) || !got.GetPeriodEnd().AsTime().Equal(prevEnd) {
		t.Fatalf("snapshot window = %v..%v, want %v..%v", got.GetPeriodStart().AsTime(), got.GetPeriodEnd().AsTime(), prevStart, prevEnd)
	}
	if got.GetTotalSpentUsd() != "4.250000" || got.GetReservedUsd() != "0.500000" {
		t.Fatalf("snapshot total/reserved = %q/%q", got.GetTotalSpentUsd(), got.GetReservedUsd())
	}
	// created_at boundary: both settled messages created in the period count,
	// including the one settled after the boundary; the unsettled row does not.
	if got.GetSettledMessageCostUsd() != "3.750000" || got.GetMessageCount() != 2 {
		t.Fatalf("snapshot settled cost/count = %q/%d", got.GetSettledMessageCostUsd(), got.GetMessageCount())
	}
	if got.GetDelegationSpentUsd() != "0.300000" || got.GetDelegationReservedUsd() != "0.050000" {
		t.Fatalf("snapshot delegation = %q/%q", got.GetDelegationSpentUsd(), got.GetDelegationReservedUsd())
	}
	if got.GetSessionCount() != 1 {
		t.Fatalf("snapshot session count = %d, want 1", got.GetSessionCount())
	}
	if !strings.Contains(got.GetDimensionsJson(), `"legacy_budget_period_spent_usd"`) ||
		!strings.Contains(got.GetDimensionsJson(), `3.750000`) {
		t.Fatalf("dimensions missing legacy spend: %s", got.GetDimensionsJson())
	}
	generatedAt := got.GetGeneratedAt()

	page2, err := f.adminSvc.ListUsageSnapshots(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: f.ws.String(),
		Limit:       1,
		Offset:      1,
	}))
	if err != nil {
		t.Fatalf("ListUsageSnapshots page 2 as viewer: %v", err)
	}
	if len(page2.Msg.GetSnapshots()) != 1 || !page2.Msg.GetSnapshots()[0].GetPeriodStart().AsTime().Equal(olderStart) {
		t.Fatalf("page 2 snapshot = %+v", page2.Msg.GetSnapshots())
	}
	if page2.Msg.GetSnapshots()[0].GetTotalSpentUsd() != "0.000000" {
		t.Fatalf("zero-spend snapshot total = %q", page2.Msg.GetSnapshots()[0].GetTotalSpentUsd())
	}

	filtered, err := f.adminSvc.ListUsageSnapshots(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: f.ws.String(),
		PeriodStart: timestamppb.New(prevStart),
		PeriodEnd:   timestamppb.New(prevEnd),
	}))
	if err != nil {
		t.Fatalf("filtered ListUsageSnapshots: %v", err)
	}
	if filtered.Msg.GetTotalCount() != 1 || len(filtered.Msg.GetSnapshots()) != 1 {
		t.Fatalf("filtered snapshots = %d/%d", filtered.Msg.GetTotalCount(), len(filtered.Msg.GetSnapshots()))
	}

	if _, err := f.adminSvc.ListUsageSnapshots(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: f.otherWS.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace snapshot list = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.ListUsageSnapshots(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign snapshot list = %v, want PermissionDenied", err)
	}

	// Historical summary is served from the immutable snapshot, while the
	// current period stays live.
	historical, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
		PeriodStart: timestamppb.New(prevStart),
		PeriodEnd:   timestamppb.New(prevEnd),
	}))
	if err != nil {
		t.Fatalf("historical GetUsageSummary: %v", err)
	}
	if historical.Msg.GetSource() != "snapshot" {
		t.Fatalf("historical source = %q, want snapshot", historical.Msg.GetSource())
	}
	if historical.Msg.GetTotalSpentUsd() != "4.250000" || historical.Msg.GetReservedUsd() != "0.500000" {
		t.Fatalf("historical total/reserved = %q/%q", historical.Msg.GetTotalSpentUsd(), historical.Msg.GetReservedUsd())
	}
	if historical.Msg.GetMessageCount() != 2 || historical.Msg.GetSessionCount() != 1 {
		t.Fatalf("historical counts = %d/%d", historical.Msg.GetSessionCount(), historical.Msg.GetMessageCount())
	}
	if historical.Msg.GetDelegationSpentUsd() != "0.300000" {
		t.Fatalf("historical delegation = %q", historical.Msg.GetDelegationSpentUsd())
	}
	if !historical.Msg.GetGeneratedAt().AsTime().Equal(generatedAt.AsTime()) {
		t.Fatalf("historical generated_at = %v, want snapshot %v", historical.Msg.GetGeneratedAt().AsTime(), generatedAt.AsTime())
	}

	live, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("live GetUsageSummary: %v", err)
	}
	if live.Msg.GetSource() != "live" {
		t.Fatalf("current source = %q, want live", live.Msg.GetSource())
	}

	// A closed window with no snapshot still uses live aggregation.
	noSnapshot, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
		PeriodStart: timestamppb.New(olderStart.AddDate(0, -2, 0)),
		PeriodEnd:   timestamppb.New(olderStart.AddDate(0, -1, 0)),
	}))
	if err != nil {
		t.Fatalf("closed window without snapshot: %v", err)
	}
	if noSnapshot.Msg.GetSource() != "live" || noSnapshot.Msg.GetTotalSpentUsd() != "0.000000" {
		t.Fatalf("closed no-snapshot summary = source %q total %q", noSnapshot.Msg.GetSource(), noSnapshot.Msg.GetTotalSpentUsd())
	}
}

func TestUsageSnapshotSweeperCapturesIdleWorkspaceOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var currentStart, oldStart, oldEnd time.Time
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT date_trunc('month', now()) - interval '2 months',
			       date_trunc('month', now()) - interval '1 month',
			       date_trunc('month', now())`).Scan(&oldStart, &oldEnd, &currentStart); err != nil {
			return err
		}
		// Keep the shared fixture workspace in the live current period so the
		// sweep must not touch it.
		_, err := tx.Exec(ctx, `
			UPDATE workspaces
			SET budget_period_start = date_trunc('month', now()),
			    budget_period_spent_usd = 0.000000
			WHERE id = $1`, f.ws)
		return err
	}); err != nil {
		t.Fatalf("resolve sweep windows: %v", err)
	}

	idleWS := uuid.New()
	idleAgent := uuid.New()
	idleSession := uuid.New()
	idleMessage := uuid.New()
	delegation := uuid.New()
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode, monthly_budget_usd,
			                        budget_period_start, budget_period_spent_usd)
			VALUES ($1, $2, $3, 'team', 20.000000, $4, 6.500000)`,
			idleWS, "idle-sweep-"+idleWS.String()[:8], f.owner, oldStart); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`,
			idleWS, f.owner); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, $3, $4, true)`,
			idleAgent, idleWS, "idle-agent-"+idleAgent.String()[:8], f.modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, created_at, updated_at
			) VALUES ($1, $2, $3, 'idle snapshot', 5.000000, 6.000000, 0.100000,
				'completed', $4, $4)`,
			idleSession, idleWS, idleAgent, oldStart.Add(time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (
				id, session_id, device_id, model_id, role, status, token_usage,
				cost_usd, created_at, settled_at
			) VALUES ($1, $2, $3, $4, 'assistant', 'completed',
				jsonb_build_object('input', 100, 'output', 50), 6.000000, $5, $5)`,
			idleMessage, idleSession, f.deviceGranted, f.modelID, oldStart.Add(2*time.Hour)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO agent_delegations (
				id, workspace_id, parent_session_id, source_agent_id, source_device_id,
				target_agent_id, target_device_id, budget_limit_usd, spent_usd,
				reserved_budget_usd, status, created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $6, $5, 1.000000, 0.500000, 0.000000,
				'completed', $7, $7)`,
			delegation, idleWS, idleSession, idleAgent, f.deviceGranted, f.globalAgentID,
			oldStart.Add(3*time.Hour))
		return err
	}); err != nil {
		t.Fatalf("seed idle workspace: %v", err)
	}
	t.Cleanup(func() {
		_ = db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, idleWS)
			return err
		})
	})

	sweeper, err := admin.NewUsageSnapshotSweeper(f.sys, admin.UsageSnapshotSweeperConfig{
		Interval: time.Hour, BatchSize: 100, MaxBatches: 5,
	})
	if err != nil {
		t.Fatalf("NewUsageSnapshotSweeper: %v", err)
	}
	if _, err := sweeper.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}

	var count int
	var total, reserved, settled, legacy string
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*), COALESCE(max(total_spent_usd), 0)::text,
			       COALESCE(max(reserved_usd), 0)::text,
			       COALESCE(max(settled_message_cost_usd), 0)::text,
			       COALESCE(max(dimensions->>'legacy_budget_period_spent_usd'), '')
			FROM usage_period_snapshots
			WHERE workspace_id = $1
			  AND period_kind = 'budget_period'
			  AND period_start = $2
			  AND period_end = $3`,
			idleWS, oldStart, oldEnd,
		).Scan(&count, &total, &reserved, &settled, &legacy)
	}); err != nil {
		t.Fatalf("read idle snapshot: %v", err)
	}
	if count != 1 || total != "6.000000" || reserved != "0.100000" || settled != "6.000000" || legacy != "6.500000" {
		t.Fatalf("idle snapshot count=%d total=%q reserved=%q settled=%q legacy=%q",
			count, total, reserved, settled, legacy)
	}

	var currentSnapshots int
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM usage_period_snapshots
			WHERE workspace_id = $1 AND period_start = $2`,
			f.ws, currentStart,
		).Scan(&currentSnapshots)
	}); err != nil {
		t.Fatalf("count current-period snapshots: %v", err)
	}
	if currentSnapshots != 0 {
		t.Fatalf("current period was snapshotted %d times, want 0", currentSnapshots)
	}

	if _, err := sweeper.SweepOnce(ctx); err != nil {
		t.Fatalf("second SweepOnce: %v", err)
	}
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM usage_period_snapshots WHERE workspace_id = $1`, idleWS,
		).Scan(&count)
	}); err != nil {
		t.Fatalf("count after second sweep: %v", err)
	}
	if count != 1 {
		t.Fatalf("idle snapshots after retry = %d, want 1 (idempotent)", count)
	}
}
