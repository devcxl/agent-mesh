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
// It answers "what should this device execute next?" without claiming anything:
//
//   - WORK_KIND_PENDING_TURN: a follow-up turn on a `waiting_input` session that
//     is already bound to the caller's device.
//   - WORK_KIND_QUEUED: a queued task session the caller may start. Assigned
//     rows match the device exactly; unassigned rows are offered to any device
//     with an `execute` grant, and the later claim resolves the race.
//
// Both lanes require the device to be online/busy and to have workspace and
// device `max_concurrent_sessions` headroom, so a daemon never claims work it
// cannot start. Worktree paths are projected only for worktrees hosted by the
// caller. The RPC performs no writes and holds no transaction across the wait;
// the daemon follows up with SessionClaim/AcquireWorktreeLease, which own the
// mutation and the race resolution.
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

	// The long-poll reuses the request context so a client disconnect or server
	// shutdown ends the loop immediately.
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		work, err := s.listDeviceWork(ctx, deviceID, excludePG, int(limit))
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

// listDeviceWork runs one read-only poll. Each call opens its own system-scoped
// transaction so the long-poll never pins a connection or a snapshot while
// waiting. The device identity is a bound parameter; the queries themselves
// enforce the `execute` grant, workspace boundary, online status and capacity.
func (s *Server) listDeviceWork(ctx context.Context, deviceID uuid.UUID, exclude []pgtype.UUID, limit int) ([]*hubv1.SessionWork, error) {
	out := make([]*hubv1.SessionWork, 0, limit)
	devicePG := sessionUUIDToPG(deviceID)
	if exclude == nil {
		exclude = make([]pgtype.UUID, 0)
	}
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)

		// Approval resume first: a session stranded in waiting_approval (or whose
		// decision landed while no node was running) already holds an active slot
		// and must be reattached before any new work is started.
		approvals, err := q.DaemonListApprovalResumeWork(ctx, db.DaemonListApprovalResumeWorkParams{
			DeviceID:          devicePG,
			ExcludeSessionIds: exclude,
			RowLimit:          int32(limit),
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
			DeviceID:          devicePG,
			ExcludeSessionIds: exclude,
			RowLimit:          int32(limit - len(out)),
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
			DeviceID:          devicePG,
			ExcludeSessionIds: exclude,
			RowLimit:          int32(limit - len(out)),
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
