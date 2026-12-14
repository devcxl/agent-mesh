package gateway

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const approvalWaiterSweepLimit = 100

// sweepExpiredApprovalWaitersTx removes a bounded batch of expired waiter
// rows. Only rows whose expires_at is already in the past are deleted; a row
// renewed concurrently is skipped by the predicate, so live waiters are never
// removed.
func sweepExpiredApprovalWaitersTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM approval_waiters
		WHERE ctid IN (
			SELECT ctid FROM approval_waiters
			WHERE expires_at <= clock_timestamp()
			ORDER BY expires_at ASC
			LIMIT $1
		)`, approvalWaiterSweepLimit)
	return err
}

// deleteApprovalWaiterTx removes the waiter lease for a completed/terminal or
// parked session so it cannot suppress a future approval pause.
func deleteApprovalWaiterTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) error {
	_, err := tx.Exec(ctx, `DELETE FROM approval_waiters WHERE session_id = $1`, sessionID)
	return err
}
