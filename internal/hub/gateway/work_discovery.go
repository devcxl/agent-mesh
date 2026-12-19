package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	// defaultWorkDiscoveryTimeoutSeconds bounds one WaitForWork long-poll.
	defaultWorkDiscoveryTimeoutSeconds int32 = 30
	// maxWorkDiscoveryTimeoutSeconds clamps caller-supplied poll budgets.
	maxWorkDiscoveryTimeoutSeconds int32 = 60
	// defaultWorkDiscoveryLimit is one item per poll: a daemon should pick one
	// unit of work, execute it, then poll again rather than hoard a batch.
	defaultWorkDiscoveryLimit int32 = 1
	// maxWorkDiscoveryLimit caps a single response.
	maxWorkDiscoveryLimit int32 = 16
	// workDiscoveryPollInterval is the DB re-check cadence while idle.
	workDiscoveryPollInterval = 500 * time.Millisecond
)

// WaitForWork is the internal, device-authenticated work-discovery long-poll for
// a resident node daemon.
//
// It answers "what should this device execute next?" without claiming the
// offered work:
//
//   - WORK_KIND_APPROVAL_RESUME: a session stranded in waiting_approval/active
//     with a dangling approval-gated tool_use head (decision may already have
//     landed).
//   - WORK_KIND_PENDING_TURN: a follow-up turn on a `waiting_input` session that
//     is already bound to the caller's device.
//   - WORK_KIND_QUEUED: a queued task session, or an active task session
//     started online that has not been leased yet (no execution fencing token
//     and no live worktree lease), the caller may start. Assigned rows match
//     the device exactly; unassigned rows are offered to any device with an
//     `execute` grant, and the later claim resolves the race.
//
// All lanes require the device to be online/busy and to have workspace and
// device `max_concurrent_sessions` headroom, so a daemon never claims work it
// cannot start. Worktree paths are projected only for worktrees hosted by the
// caller. Before projecting work, discovery may run a bounded, current-device-
// authorized reconciliation of permanently stale approval epochs (marking the
// stranded session failed, cancelling only never-started current-batch
// approvals, annotating ambiguous claims, removing its waiter row). The
// offered work itself is never claimed or leased here; the daemon follows up
// with SessionClaim/AcquireWorktreeLease, which own that mutation and race
// resolution. No transaction is held across the long-poll wait.
//
// Authorization is device-only: a user-scoped caller is rejected with
// PermissionDenied. The RPC is internal-plane only (also reachable through the
// authenticated WSS tunnel, which proxies to the internal mux).
func (s *Server) WaitForWork(
	ctx context.Context,
	req *connect.Request[hubv1.WaitForWorkRequest],
) (*connect.Response[hubv1.WaitForWorkResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}

	scope, ok := s.scopeExtractor(ctx)
	if !ok || scope.DeviceID == nil || *scope.DeviceID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("WaitForWork requires an authenticated device"))
	}
	deviceID := *scope.DeviceID

	timeout := req.Msg.GetTimeoutSeconds()
	if timeout <= 0 {
		timeout = defaultWorkDiscoveryTimeoutSeconds
	}
	if timeout > maxWorkDiscoveryTimeoutSeconds {
		timeout = maxWorkDiscoveryTimeoutSeconds
	}
	limit := req.Msg.GetLimit()
	if limit <= 0 {
		limit = defaultWorkDiscoveryLimit
	}
	if limit > maxWorkDiscoveryLimit {
		limit = maxWorkDiscoveryLimit
	}

	excludePG := make([]pgtype.UUID, 0, len(req.Msg.GetExcludeSessionIds()))
	for _, raw := range req.Msg.GetExcludeSessionIds() {
		excluded, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || excluded == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid exclude_session_ids entry %q", raw))
		}
		excludePG = append(excludePG, sessionUUIDToPG(excluded))
	}
	excludeWorktreesPG := make([]pgtype.UUID, 0, len(req.Msg.GetExcludeWorktreeIds()))
	for _, raw := range req.Msg.GetExcludeWorktreeIds() {
		excluded, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || excluded == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid exclude_worktree_ids entry %q", raw))
		}
		excludeWorktreesPG = append(excludeWorktreesPG, sessionUUIDToPG(excluded))
	}

	// The long-poll reuses the request context so a client disconnect or server
	// shutdown ends the loop immediately.
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		work, err := s.listDeviceWork(ctx, deviceID, excludePG, excludeWorktreesPG, int(limit))
		if err != nil {
			return nil, err
		}
		if len(work) > 0 {
			return connect.NewResponse(&hubv1.WaitForWorkResponse{Work: work}), nil
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return connect.NewResponse(&hubv1.WaitForWorkResponse{}), nil
		}
		wait := workDiscoveryPollInterval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// listDeviceWork runs one poll. Each call opens its own system-scoped
// transaction so the long-poll never pins a connection or a snapshot while
// waiting. The device identity is a bound parameter; the queries themselves
// enforce the `execute` grant, workspace boundary, online status and capacity.
// The only writes in the transaction are the bounded stale-approval
// reconciliation for that same currently authorized device.
func (s *Server) listDeviceWork(ctx context.Context, deviceID uuid.UUID, exclude []pgtype.UUID, excludeWorktrees []pgtype.UUID, limit int) ([]*hubv1.SessionWork, error) {
	out := make([]*hubv1.SessionWork, 0, limit)
	devicePG := sessionUUIDToPG(deviceID)
	if exclude == nil {
		exclude = make([]pgtype.UUID, 0)
	}
	if excludeWorktrees == nil {
		excludeWorktrees = make([]pgtype.UUID, 0)
	}
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Reconcile permanently stale approval epochs before discovery. A session
		// whose worktree epoch advanced past its own token can never re-acquire;
		// leaving it in waiting_approval would make it win discovery forever.
		if err := reconcileStaleApprovalEpochsTx(ctx, tx, deviceID); err != nil {
			return fmt.Errorf("reconcile stale approval epochs: %w", err)
		}
		q := db.New(tx)

		// Approval resume first: a session stranded in waiting_approval (or whose
		// decision landed while no node was running) already holds an active slot
		// and must be reattached before any new work is started.
		approvals, err := q.DaemonListApprovalResumeWork(ctx, db.DaemonListApprovalResumeWorkParams{
			DeviceID:           devicePG,
			ExcludeSessionIds:  exclude,
			ExcludeWorktreeIds: excludeWorktrees,
			RowLimit:           int32(limit),
		})
		if err != nil {
			return fmt.Errorf("list approval resume work: %w", err)
		}
		for _, row := range approvals {
			item := newSessionWork(hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME,
				row.SessionID, row.TaskID, row.WorkspaceID, row.AgentID, row.WorktreeID,
				row.HeadMessageID, row.ModelID, row.Title, row.SystemPrompt, row.WorktreePath)
			item.ApprovalBatchId = sessionUUIDStr(row.ApprovalBatchID)
			item.ApprovalExpectedFencingToken = row.ApprovalExpectedFencingToken
			out = append(out, item)
		}
		if len(out) >= limit {
			return nil
		}

		// Pending turns next: they are user-visible follow-ups on an idle
		// session and should not queue behind a deep task backlog.
		pending, err := q.DaemonListPendingTurnWork(ctx, db.DaemonListPendingTurnWorkParams{
			DeviceID:           devicePG,
			ExcludeSessionIds:  exclude,
			ExcludeWorktreeIds: excludeWorktrees,
			RowLimit:           int32(limit - len(out)),
		})
		if err != nil {
			return fmt.Errorf("list pending turn work: %w", err)
		}
		for _, row := range pending {
			out = append(out, newSessionWork(hubv1.WorkKind_WORK_KIND_PENDING_TURN,
				row.SessionID, row.TaskID, row.WorkspaceID, row.AgentID, row.WorktreeID,
				row.HeadMessageID, row.ModelID, row.Title, row.SystemPrompt, row.WorktreePath))
		}
		if len(out) >= limit {
			return nil
		}

		queued, err := q.DaemonListQueuedWork(ctx, db.DaemonListQueuedWorkParams{
			DeviceID:           devicePG,
			ExcludeSessionIds:  exclude,
			ExcludeWorktreeIds: excludeWorktrees,
			RowLimit:           int32(limit - len(out)),
		})
		if err != nil {
			return fmt.Errorf("list queued work: %w", err)
		}
		for _, row := range queued {
			out = append(out, newSessionWork(hubv1.WorkKind_WORK_KIND_QUEUED,
				row.SessionID, row.TaskID, row.WorkspaceID, row.AgentID, row.WorktreeID,
				row.HeadMessageID, row.ModelID, row.Title, row.SystemPrompt, row.WorktreePath))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// reconcileStaleApprovalEpochsTx terminates sessions whose approval pause can
// never be resumed: their worktree fencing epoch advanced past the session's
// recorded epoch after another session acquired/released the worktree. The
// reconciler is scoped to the authenticated requester and re-validates that
// device is online/busy, still holds a workspace execute grant, owns the
// worktree host, and is the session's assigned device; a revoked/downgraded
// caller cannot mutate anything.
//
// For each stranded session it deterministically fails the session, cancels
// ONLY never-started approvals of the current head batch (no claim row or only
// an `authorized` claim), preserves completed claims and all historical turn
// decisions, annotates ambiguous in-flight claims without rewriting their
// decision, and removes its waiter row. Resolved non-executable decisions on
// the dangling head are reconciled too (the session fails; the decided row is
// preserved). The offering query independently excludes stale epochs so a
// skipped/locked/overflow session can never win discovery and starve work.
func reconcileStaleApprovalEpochsTx(ctx context.Context, tx pgx.Tx, deviceID uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT s.id, s.head_message_id, s.workspace_id
		FROM sessions s
		JOIN devices d
		  ON d.id = $1
		 AND d.id = s.device_id
		 AND d.status IN ('online', 'busy')
		JOIN device_workspaces dw
		  ON dw.device_id = d.id
		 AND dw.workspace_id = s.workspace_id
		 AND dw.access_mode = 'execute'
		JOIN worktrees w
		  ON w.id = s.worktree_id
		 AND w.workspace_id = s.workspace_id
		 AND w.device_id = d.id
		WHERE s.device_id = $1
		  AND s.workspace_id = dw.workspace_id
		  AND s.status IN ('waiting_approval', 'active')
		  AND s.execution_fencing_token IS NOT NULL
		  AND s.worktree_id IS NOT NULL
		  AND w.fencing_token > s.execution_fencing_token
		  AND EXISTS (
		      SELECT 1
		      FROM tool_approvals ta
		      JOIN message_blocks mb
		        ON mb.id = ta.message_block_id
		       AND mb.session_id = ta.session_id
		      JOIN messages m
		        ON m.id = mb.message_id
		       AND m.session_id = s.id
		      WHERE ta.workspace_id = s.workspace_id
		        AND ta.session_id = s.id
		        AND mb.block_type = 'tool_use'
		        AND mb.tool_call_id IS NOT NULL
		        AND mb.message_id = s.head_message_id
		  )
		ORDER BY s.updated_at ASC, s.id ASC
		FOR UPDATE OF s SKIP LOCKED
		LIMIT 100`,
		devicePG(deviceID),
	)
	if err != nil {
		return err
	}
	type strandedSession struct {
		id        uuid.UUID
		headID    *uuid.UUID
		workspace uuid.UUID
	}
	var sessions []strandedSession
	for rows.Next() {
		var row strandedSession
		if err := rows.Scan(&row.id, &row.headID, &row.workspace); err != nil {
			rows.Close()
			return err
		}
		sessions = append(sessions, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	const (
		staleReason          = "approval_execution_epoch_stale: worktree fencing epoch advanced past the session epoch after another session acquired the worktree"
		ambiguousClaimReason = "approval_execution_ambiguous_claim: in-flight execution claim for stale epoch requires manual reconciliation"
	)
	for _, sess := range sessions {
		var transitioned bool
		if err := tx.QueryRow(ctx, `
			SELECT transitioned FROM session_execution_finish($1, 'failed', $2, NULL, NULL)`,
			sess.id, staleReason,
		).Scan(&transitioned); err != nil {
			return err
		}
		if sess.headID == nil {
			continue
		}
		// Cancel only current-head batch members that never started execution.
		if _, err := tx.Exec(ctx, `
			UPDATE tool_approvals ta
			SET status = 'cancelled',
			    decided_at = COALESCE(ta.decided_at, clock_timestamp()),
			    decision_note = CASE
			        WHEN ta.decision_note IS NULL OR btrim(ta.decision_note) = '' THEN $3
			        ELSE ta.decision_note
			    END
			FROM message_blocks mb, messages m
			WHERE ta.workspace_id = $4
			  AND ta.session_id = $1
			  AND mb.id = ta.message_block_id
			  AND mb.session_id = ta.session_id
			  AND mb.workspace_id = ta.workspace_id
			  AND m.id = mb.message_id
			  AND m.session_id = ta.session_id
			  AND mb.block_type = 'tool_use'
			  AND mb.message_id = $2
			  AND ta.status IN ('pending', 'approved', 'modified_approved')
			  AND NOT EXISTS (
			      SELECT 1 FROM approval_execution_claims c
			      WHERE c.approval_id = ta.id
			        AND c.status IN ('claimed', 'completed')
			  )`,
			sess.id, *sess.headID, staleReason, sess.workspace,
		); err != nil {
			return err
		}
		// Preserve ambiguous in-flight claims (may have side effects) but make
		// the manual-reconciliation requirement explicit on the decision note.
		if _, err := tx.Exec(ctx, `
			UPDATE tool_approvals ta
			SET decision_note = CASE
			        WHEN ta.decision_note IS NULL OR btrim(ta.decision_note) = '' THEN $3
			        ELSE ta.decision_note || ' | ' || $3
			    END
			FROM message_blocks mb, messages m
			WHERE ta.workspace_id = $4
			  AND ta.session_id = $1
			  AND mb.id = ta.message_block_id
			  AND mb.session_id = ta.session_id
			  AND mb.workspace_id = ta.workspace_id
			  AND m.id = mb.message_id
			  AND m.session_id = ta.session_id
			  AND mb.block_type = 'tool_use'
			  AND mb.message_id = $2
			  AND ta.status IN ('approved', 'modified_approved')
			  AND EXISTS (
			      SELECT 1 FROM approval_execution_claims c
			      WHERE c.approval_id = ta.id
			        AND c.status = 'claimed'
			  )`,
			sess.id, *sess.headID, ambiguousClaimReason, sess.workspace,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM approval_waiters WHERE session_id = $1`, sess.id); err != nil {
			return err
		}
	}
	return nil
}

func devicePG(id uuid.UUID) pgtype.UUID { return sessionUUIDToPG(id) }

// newSessionWork maps the shared queued/pending projection into the RPC DTO.
// Nullable ids degrade to empty strings so the daemon can detect missing
// context instead of receiving a zero UUID. worktree_path is populated only
// when the query joined a worktree owned by the caller.
func newSessionWork(
	kind hubv1.WorkKind,
	sessionID, taskID, workspaceID, agentID, worktreeID, headMessageID, modelID pgtype.UUID,
	title, systemPrompt string,
	worktreePath *string,
) *hubv1.SessionWork {
	work := &hubv1.SessionWork{
		SessionId:               sessionUUIDStr(sessionID),
		TaskId:                  sessionUUIDStr(taskID),
		WorkspaceId:             sessionUUIDStr(workspaceID),
		WorktreeId:              sessionUUIDStr(worktreeID),
		AgentId:                 sessionUUIDStr(agentID),
		ModelId:                 sessionUUIDStr(modelID),
		SystemPrompt:            systemPrompt,
		Kind:                    kind,
		HeadMessageId:           sessionUUIDStr(headMessageID),
		ExecutionTimeoutSeconds: defaultExecutionTimeoutSeconds,
		Title:                   title,
	}
	if work.WorktreeId != "" && worktreePath != nil {
		work.WorktreePath = *worktreePath
	}
	return work
}
