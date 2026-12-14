package gateway

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
)

const approvalWaiterSweepLimit = 100

// sweepExpiredApprovalWaiters removes a bounded batch of expired waiter rows.
// Only rows whose expires_at is already in the past are deleted; rows are
// locked FOR UPDATE SKIP LOCKED so the sweep never waits on a concurrently
// renewed/locked waiter and never deletes a live row. It runs in its own
// maintenance transaction, never interleaving session-row locks with heartbeat
// or terminal cleanup (which both lock session -> waiter consistently).
func (s *Server) sweepExpiredApprovalWaiters(ctx context.Context) error {
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			WITH doomed AS (
				SELECT ctid FROM approval_waiters
				WHERE expires_at <= clock_timestamp()
				ORDER BY expires_at ASC
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			DELETE FROM approval_waiters w
			USING doomed d
			WHERE w.ctid = d.ctid`, approvalWaiterSweepLimit)
		return err
	})
}

// deleteApprovalWaiterTx removes the waiter lease for a completed/terminal or
// parked session so it cannot suppress a future approval pause.
func deleteApprovalWaiterTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) error {
	_, err := tx.Exec(ctx, `DELETE FROM approval_waiters WHERE session_id = $1`, sessionID)
	return err
}
