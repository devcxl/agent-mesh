package real_e2e

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

// testAdminUsageSnapshots proves that a workspace owner can read an immutable
// closed-period snapshot and that an exactly matching historical summary is
// served from it over the real public listener. Snapshot capture itself is
// covered by the DB integration suites; this seeds the row directly.
func testAdminUsageSnapshots(t *testing.T, f *e2eFixture) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	owner := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	created, err := owner.auth.CreateWorkspace(ctx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:           "Real E2E Usage Snapshots " + uuid.NewString()[:8],
		WorkspaceMode:  authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		IdempotencyKey: "real-e2e-usage-snap-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("create snapshot workspace: %v", err)
	}
	wsID := created.Msg.GetWorkspace().GetId()
	if _, err := uuid.Parse(wsID); err != nil {
		t.Fatalf("created workspace id = %q: %v", wsID, err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		tx, err := f.h.adminPool.Begin(cleanCtx)
		if err != nil {
			t.Logf("cleanup snapshot workspace begin: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(cleanCtx) }()
		if _, err := tx.Exec(cleanCtx, `SET LOCAL app.rls_mode = 'system'`); err != nil {
			t.Logf("cleanup snapshot workspace system mode: %v", err)
			return
		}
		if _, err := tx.Exec(cleanCtx, `DELETE FROM workspaces WHERE id = $1`, wsID); err != nil {
			t.Logf("cleanup snapshot workspace: %v", err)
			return
		}
		_ = tx.Commit(cleanCtx)
	})

	var periodStart, periodEnd time.Time
	if err := f.h.adminPool.QueryRow(ctx, `
		SELECT date_trunc('month', now()) - interval '1 month', date_trunc('month', now())`,
	).Scan(&periodStart, &periodEnd); err != nil {
		t.Fatalf("resolve previous month: %v", err)
	}
	snapshotID := uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO usage_period_snapshots (
			id, workspace_id, period_kind, period_start, period_end,
			total_spent_usd, reserved_usd, settled_message_cost_usd,
			delegation_spent_usd, delegation_reserved_usd,
			session_count, message_count, dimensions
		) VALUES ($1, $2, 'budget_period', $3, $4,
			12.345600, 0.500000, 9.876500, 1.250000, 0.000000, 3, 7,
			'{"legacy_budget_period_spent_usd":9.876500}'::jsonb)`,
		snapshotID, wsID, periodStart, periodEnd); err != nil {
		t.Fatalf("seed usage snapshot: %v", err)
	}

	ws := newClients(f.publicURL, f.ownerCfg.AccessToken, wsID)
	list, err := ws.admin.ListUsageSnapshots(ctx, connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: wsID,
	}))
	if err != nil {
		t.Fatalf("public ListUsageSnapshots: %v", err)
	}
	if list.Msg.GetTotalCount() != 1 || len(list.Msg.GetSnapshots()) != 1 {
		t.Fatalf("snapshot list total=%d len=%d", list.Msg.GetTotalCount(), len(list.Msg.GetSnapshots()))
	}
	got := list.Msg.GetSnapshots()[0]
	if got.GetId() != snapshotID.String() || got.GetTotalSpentUsd() != "12.345600" ||
		got.GetSettledMessageCostUsd() != "9.876500" || got.GetSessionCount() != 3 || got.GetMessageCount() != 7 {
		t.Fatalf("snapshot projection = %+v", got)
	}

	summary, err := ws.admin.GetUsageSummary(ctx, connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: wsID,
		PeriodStart: timestamppb.New(periodStart),
		PeriodEnd:   timestamppb.New(periodEnd),
	}))
	if err != nil {
		t.Fatalf("public historical GetUsageSummary: %v", err)
	}
	if summary.Msg.GetSource() != "snapshot" || summary.Msg.GetTotalSpentUsd() != "12.345600" ||
		summary.Msg.GetReservedUsd() != "0.500000" || summary.Msg.GetDelegationSpentUsd() != "1.250000" {
		t.Fatalf("historical summary = source=%q total=%q reserved=%q delegation=%q",
			summary.Msg.GetSource(), summary.Msg.GetTotalSpentUsd(), summary.Msg.GetReservedUsd(), summary.Msg.GetDelegationSpentUsd())
	}

	// The current period has no snapshot and stays live.
	current, err := ws.admin.GetUsageSummary(ctx, connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: wsID,
	}))
	if err != nil {
		t.Fatalf("public current GetUsageSummary: %v", err)
	}
	if current.Msg.GetSource() != "live" {
		t.Fatalf("current summary source = %q, want live", current.Msg.GetSource())
	}

	// Body/header workspace mismatch is rejected before any read.
	if _, err := ws.admin.ListUsageSnapshots(ctx, connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
		WorkspaceId: f.boot.WorkspaceID,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("snapshot body/header mismatch = %v, want InvalidArgument", err)
	}
}
