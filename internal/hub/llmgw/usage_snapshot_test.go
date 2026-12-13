package llmgw_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/llmgw"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// TestUsagePeriodSnapshotOnSettlementRollover proves the settlement path
// captures the closed budget period before resetting the workspace
// accumulator, keeps the current period live, is idempotent on replay, and
// attributes message cost by created_at while reporting delegation separately.
func TestUsagePeriodSnapshotOnSettlementRollover(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var oldStart, currentStart time.Time
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT date_trunc('month', now()) - interval '1 month',
			       date_trunc('month', now())`).Scan(&oldStart, &currentStart)
	}); err != nil {
		t.Fatalf("resolve month windows: %v", err)
	}

	userID := uuid.New()
	wsID := uuid.New()
	deviceID := uuid.New()
	providerID := uuid.New()
	modelID := uuid.New()
	agentID := uuid.New()
	oldSessionID := uuid.New()
	newSessionID := uuid.New()
	oldMessageID := uuid.New()
	lateMessageID := uuid.New()
	unsettledMessageID := uuid.New()
	newMessageID := uuid.New()
	delegationID := uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Snapshot Owner', 'member')`,
			userID, userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (
				id, name, owner_user_id, workspace_mode, monthly_budget_usd,
				budget_period_start, budget_period_spent_usd
			) VALUES ($1, $2, $3, 'team', 10.000000, $4, 2.000000)`,
			wsID, "snapshot-rollover-"+wsID.String()[:8], userID, oldStart); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`,
			wsID, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id)
			VALUES ($1, $2, 'snapshot-node', 'server_node', $3)`,
			deviceID, "fp-"+deviceID.String(), userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			providerID, "snapshot-provider-"+providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, $3, 'Snapshot Model', 8192, 2048)`,
			modelID, providerID, "snapshot-model-"+modelID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, 'snapshot-agent', $3, true)`,
			agentID, wsID, modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, created_at, updated_at
			) VALUES
				($1, $3, $4, 'closed period', 5.000000, 2.000000, 0.200000, 'completed', $5, $5),
				($2, $3, $4, 'new period', 5.000000, 0.000000, 0.000000, 'active', now(), now())`,
			oldSessionID, newSessionID, wsID, agentID, oldStart.Add(time.Hour)); err != nil {
			return err
		}
		for _, message := range []struct {
			id      uuid.UUID
			session uuid.UUID
			cost    string
			created time.Time
			settled *time.Time
			status  string
		}{
			{oldMessageID, oldSessionID, "2.000000", oldStart.Add(2 * time.Hour), timePtr(oldStart.Add(2 * time.Hour)), "completed"},
			// Created in the closed period, settled after the boundary. The
			// snapshot uses created_at, matching the live admin aggregation.
			{lateMessageID, oldSessionID, "0.500000", oldStart.Add(3 * time.Hour), timePtr(currentStart.Add(time.Hour)), "completed"},
			{unsettledMessageID, oldSessionID, "9.000000", oldStart.Add(4 * time.Hour), nil, "completed"},
			{newMessageID, newSessionID, "0.010000", time.Now().Add(-time.Minute), nil, "streaming"},
		} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO messages (
					id, session_id, device_id, model_id, role, status, token_usage,
					cost_usd, created_at, settled_at
				) VALUES ($1, $2, $3, $4, 'assistant', $5,
					jsonb_build_object('input', 100, 'output', 50), $6, $7, $8)`,
				message.id, message.session, deviceID, modelID, message.status,
				message.cost, message.created, message.settled); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO agent_delegations (
				id, workspace_id, parent_session_id, source_agent_id, source_device_id,
				target_agent_id, target_device_id, budget_limit_usd, spent_usd,
				reserved_budget_usd, status, created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $4, $5, 1.000000, 0.300000, 0.050000,
				'completed', $6, $6)`,
			delegationID, wsID, oldSessionID, agentID, deviceID, oldStart.Add(5*time.Hour))
		return err
	}); err != nil {
		t.Fatalf("seed snapshot rollover fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, deviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
			return nil
		})
	})

	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	res, err := llmgw.SettleMessage(ctx, appPool, &scope, llmgw.SettleMessageInput{
		MessageID: newMessageID,
		ModelID:   &modelID,
		Status:    "completed",
		Usage:     llmgw.UsageRecord{InputTokens: 100, OutputTokens: 50},
		CostUSD:   protocol.USDAmount(10_000),
	})
	if err != nil {
		t.Fatalf("SettleMessage rollover: %v", err)
	}
	if !res.Applied || res.WorkspacePeriodSpent.String() != "0.010000" {
		t.Fatalf("unexpected settlement result: %+v", res)
	}

	var (
		count       int
		total       string
		reserved    string
		settledCost string
		msgCount    int64
		sessionCnt  int64
		delegSpent  string
		delegRes    string
		legacy      string
	)
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*), COALESCE(max(total_spent_usd), 0)::text,
			       COALESCE(max(reserved_usd), 0)::text,
			       COALESCE(max(settled_message_cost_usd), 0)::text,
			       COALESCE(max(message_count), 0), COALESCE(max(session_count), 0),
			       COALESCE(max(delegation_spent_usd), 0)::text,
			       COALESCE(max(delegation_reserved_usd), 0)::text,
			       COALESCE(max(dimensions->>'legacy_budget_period_spent_usd'), '')
			FROM usage_period_snapshots
			WHERE workspace_id = $1 AND period_kind = 'budget_period'
			  AND period_start = $2 AND period_end = $3`,
			wsID, oldStart, currentStart,
		).Scan(&count, &total, &reserved, &settledCost, &msgCount, &sessionCnt, &delegSpent, &delegRes, &legacy)
	}); err != nil {
		t.Fatalf("read settlement snapshot: %v", err)
	}
	if count != 1 {
		t.Fatalf("snapshot count = %d, want 1", count)
	}
	if total != "2.000000" || reserved != "0.200000" || sessionCnt != 1 {
		t.Fatalf("snapshot session totals = total %q reserved %q sessions %d", total, reserved, sessionCnt)
	}
	if settledCost != "2.500000" || msgCount != 2 {
		t.Fatalf("snapshot message totals = cost %q count %d (want 2.500000/2)", settledCost, msgCount)
	}
	if delegSpent != "0.300000" || delegRes != "0.050000" {
		t.Fatalf("snapshot delegation = %q/%q", delegSpent, delegRes)
	}
	if legacy != "2.000000" {
		t.Fatalf("legacy accumulator = %q, want 2.000000", legacy)
	}

	var periodSpent string
	var periodMatchesCurrent bool
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT budget_period_spent_usd::text, (budget_period_start = $2)
			FROM workspaces WHERE id = $1`, wsID, currentStart).Scan(&periodSpent, &periodMatchesCurrent)
	}); err != nil {
		t.Fatalf("read workspace after rollover: %v", err)
	}
	if periodSpent != "0.010000" || !periodMatchesCurrent {
		t.Fatalf("workspace after rollover = %q current=%v, want 0.010000/true", periodSpent, periodMatchesCurrent)
	}

	// Replay settles without applying and must not create another snapshot.
	replay, err := llmgw.SettleMessage(ctx, appPool, &scope, llmgw.SettleMessageInput{
		MessageID: newMessageID,
		ModelID:   &modelID,
		Status:    "completed",
		Usage:     llmgw.UsageRecord{InputTokens: 100, OutputTokens: 50},
		CostUSD:   protocol.USDAmount(10_000),
	})
	if err != nil {
		t.Fatalf("SettleMessage replay: %v", err)
	}
	if !replay.Settled || replay.Applied {
		t.Fatalf("unexpected replay result: %+v", replay)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM usage_period_snapshots WHERE workspace_id = $1`, wsID).Scan(&count)
	}); err != nil {
		t.Fatalf("count snapshots after replay: %v", err)
	}
	if count != 1 {
		t.Fatalf("snapshot count after replay = %d, want 1", count)
	}
}

func timePtr(t time.Time) *time.Time { return &t }
