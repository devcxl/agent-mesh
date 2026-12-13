package llmgw

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const budgetPeriodSnapshotKind = "budget_period"

// captureClosedBudgetPeriod snapshots [oldStart, min(oldStart+1 month,
// currentStart)) inside the caller's transaction before the workspace budget
// accumulator is overwritten. The unique key on usage_period_snapshots makes
// concurrent settlement/preflight/sweep rollovers idempotent.
func captureClosedBudgetPeriod(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	oldStart, currentStart time.Time,
	spent pgtype.Numeric,
) error {
	var end time.Time
	if err := tx.QueryRow(ctx, `
		SELECT LEAST($1::timestamptz + interval '1 month', $2::timestamptz)`,
		oldStart, currentStart,
	).Scan(&end); err != nil {
		return fmt.Errorf("llmgw: compute closed budget period end: %w", err)
	}
	if !end.After(oldStart) {
		return nil
	}
	var snapshotID pgtype.UUID
	if err := tx.QueryRow(ctx, `
		SELECT usage_period_snapshot_capture($1::uuid, $2::text, $3::timestamptz, $4::timestamptz, $5::numeric)`,
		workspaceID, budgetPeriodSnapshotKind, oldStart, end, spent,
	).Scan(&snapshotID); err != nil {
		return fmt.Errorf("llmgw: capture usage period snapshot: %w", err)
	}
	return nil
}
