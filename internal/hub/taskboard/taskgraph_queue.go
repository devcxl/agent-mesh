package taskboard

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ---------------------------------------------------------------------------
// Device routing, offline queue and scheduler dispatch
// ---------------------------------------------------------------------------

// PrepareTaskStart gates on dependencies, then resolves device routing. An
// online device returns Queued=false so consolidation creates the session on
// its normal path; an offline target enqueues a 'queued' session.
func (s *TaskGraphService) PrepareTaskStart(ctx context.Context, workspaceID uuid.UUID, req StartRequest, actor BoardActor) (StartRoute, error) {
	scope, err := s.scopedWorkspace(ctx, workspaceID)
	if err != nil {
		return StartRoute{}, err
	}
	var out StartRoute
	var events []PendingBoardEvent
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, events, txErr = s.PrepareTaskStartTx(ctx, tx, workspaceID, req, actor)
		return txErr
	})
	if err != nil {
		return StartRoute{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return out, nil
}

// PrepareTaskStartTx is the consolidation hook for the board/session start path.
func (s *TaskGraphService) PrepareTaskStartTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, req StartRequest, actor BoardActor) (StartRoute, []PendingBoardEvent, error) {
	if req.TaskID == uuid.Nil {
		return StartRoute{}, nil, ErrTaskGraphTaskNotFound
	}
	task, err := getTaskForUpdateTx(ctx, tx, workspaceID, req.TaskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StartRoute{}, nil, ErrTaskGraphTaskNotFound
		}
		return StartRoute{}, nil, err
	}
	q := db.New(tx)
	taskRow, err := taskGraphGetTask(ctx, q, workspaceID, req.TaskID)
	if err != nil {
		return StartRoute{}, nil, err
	}
	elig, err := taskGraphBuildEligibility(ctx, q, taskRow)
	if err != nil {
		return StartRoute{}, nil, err
	}
	if elig.Archived {
		return StartRoute{}, nil, ErrTaskArchived
	}
	if elig.ActiveSessionID != nil {
		return StartRoute{}, nil, ErrTaskBusy
	}
	if !elig.Allowed {
		if req.Override == nil {
			return StartRoute{}, nil, fmt.Errorf("%w: %s", ErrStartBlocked, elig.Reason)
		}
		if subtle.ConstantTimeCompare([]byte(req.Override.Token), []byte(elig.OverrideToken)) != 1 {
			return StartRoute{}, nil, ErrStartOverrideTokenMismatch
		}
		n, err := q.DepsCountStartOverrideEvents(ctx, db.DepsCountStartOverrideEventsParams{
			WorkspaceID: pgUUID(workspaceID), TaskID: pgUUID(req.TaskID), Kind: TaskGraphEventKindStartOverride, OverrideToken: req.Override.Token,
		})
		if err != nil {
			return StartRoute{}, nil, err
		}
		if n == 0 {
			return StartRoute{}, nil, ErrStartOverrideMissing
		}
	}
	effectiveWorktreeID, err := resolveDefaultWorktreeForStartTx(ctx, tx, workspaceID, task, req)
	if err != nil {
		return StartRoute{}, nil, err
	}
	req.WorktreeID = effectiveWorktreeID
	route, err := taskGraphResolveRoute(ctx, q, workspaceID, task, req)
	if err != nil {
		return StartRoute{}, nil, err
	}
	if route.Online {
		return StartRoute{
			TaskID:     req.TaskID,
			DeviceID:   route.DeviceID,
			WorktreeID: effectiveWorktreeID,
			Source:     route.Source,
			Reason:     route.Reason,
		}, nil, nil
	}
	return s.queueTaskTx(ctx, tx, q, workspaceID, task, route, req, actor)
}

// resolveDefaultWorktreeForStartTx picks a workspace worktree when neither the
// request nor the task names one. Without this, a board "Run" leaves the
// session unbound and a worker refuses it because it has no worktree_path. The
// preference order keeps a preferred device's worktree first, then online
// devices, then the main/oldest checkout.
func resolveDefaultWorktreeForStartTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, task taskRow, req StartRequest) (*uuid.UUID, error) {
	if req.WorktreeID != nil {
		return req.WorktreeID, nil
	}
	if task.WorktreeID != nil {
		return task.WorktreeID, nil
	}
	preferred := task.PreferredDeviceID
	if req.PreferredDeviceID != nil {
		preferred = req.PreferredDeviceID
	}
	var id pgtype.UUID
	err := tx.QueryRow(ctx, `
		SELECT w.id
		FROM worktrees w
		JOIN devices d ON d.id = w.device_id
		JOIN device_workspaces dw
		  ON dw.device_id = d.id
		 AND dw.workspace_id = w.workspace_id
		 AND dw.access_mode = 'execute'
		WHERE w.workspace_id = $1
		  AND w.status = 'active'
		  AND d.status <> 'revoked'
		ORDER BY
		  CASE WHEN $2::uuid IS NOT NULL AND w.device_id = $2::uuid THEN 0 ELSE 1 END,
		  CASE WHEN d.status IN ('online', 'busy') THEN 0 ELSE 1 END,
		  w.is_main DESC,
		  w.created_at ASC,
		  w.id ASC
		LIMIT 1`,
		pgUUID(workspaceID), nullableUUIDPtr(preferred),
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := uuidFromPG(id)
	return &out, nil
}

// ClaimQueuedTask claims one queued task session for a scheduler/node.
func (s *TaskGraphService) ClaimQueuedTask(ctx context.Context, workspaceID, sessionID uuid.UUID) (DispatchResult, error) {
	var out DispatchResult
	var events []PendingBoardEvent
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		out, events, txErr = s.ClaimQueuedTaskTx(ctx, tx, workspaceID, sessionID)
		return txErr
	})
	if err != nil {
		return DispatchResult{}, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return out, nil
}

// ClaimQueuedTaskTx claims a queued session inside a system/scheduler tx.
func (s *TaskGraphService) ClaimQueuedTaskTx(ctx context.Context, tx pgx.Tx, workspaceID, sessionID uuid.UUID) (DispatchResult, []PendingBoardEvent, error) {
	// Canonical lock order: workspace -> session -> task. Holding the workspace
	// row also makes the capacity count stable for the guarded claim below.
	if err := lockWorkspaceForSessionStartTx(ctx, tx, workspaceID); err != nil {
		return DispatchResult{}, nil, err
	}
	q := db.New(tx)
	sess, err := q.DepsGetQueuedSession(ctx, db.DepsGetQueuedSessionParams{ID: pgUUID(sessionID), WorkspaceID: pgUUID(workspaceID)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return DispatchResult{}, nil, ErrQueuedSessionNotFound
		}
		return DispatchResult{}, nil, err
	}
	if sess.Status != "queued" {
		return DispatchResult{}, nil, ErrSessionNotQueued
	}
	if !sess.TaskID.Valid {
		return DispatchResult{}, nil, ErrQueuedSessionNotFound
	}
	taskID := uuidFromPG(sess.TaskID)
	task, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		return DispatchResult{}, nil, ErrQueuedSessionNotFound
	}
	if task.ArchivedAt != nil {
		return DispatchResult{}, nil, ErrTaskArchived
	}
	if task.ActiveSessionID != nil {
		return DispatchResult{}, nil, ErrTaskBusy
	}
	taskRow, err := taskGraphGetTask(ctx, q, workspaceID, taskID)
	if err != nil {
		return DispatchResult{}, nil, err
	}
	elig, err := taskGraphBuildEligibility(ctx, q, taskRow)
	if err != nil {
		return DispatchResult{}, nil, err
	}
	if !elig.Allowed {
		return DispatchResult{}, nil, fmt.Errorf("%w: %s", ErrStartBlocked, elig.Reason)
	}
	deviceID := sess.DeviceID
	if !deviceID.Valid {
		devices, err := q.DepsListRoutableDevices(ctx, db.DepsListRoutableDevicesParams{WorkspaceID: pgUUID(workspaceID), RowLimit: 1})
		if err != nil {
			return DispatchResult{}, nil, err
		}
		if len(devices) == 0 {
			return DispatchResult{}, nil, ErrNoEligibleDevice
		}
		deviceID = devices[0].ID
	} else {
		access, err := q.DepsGetDeviceAccess(ctx, db.DepsGetDeviceAccessParams{ID: deviceID, WorkspaceID: pgUUID(workspaceID)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return DispatchResult{}, nil, ErrDeviceNotEligible
			}
			return DispatchResult{}, nil, err
		}
		if access.AccessMode != "execute" {
			return DispatchResult{}, nil, ErrDeviceNotEligible
		}
		if !IsDeviceOnline(access.Status) {
			return DispatchResult{}, nil, ErrQueuedSessionDeviceOffline
		}
	}
	dev := uuidFromPG(deviceID)
	claimed, deadline, reason, capacityErr, err := claimTaskSessionGuardedTx(
		ctx, tx, taskID, sessionID, &dev, defaultDepsSessionTimeoutS)
	if err != nil {
		return DispatchResult{}, nil, err
	}
	if !claimed {
		if capacityErr != nil {
			// Leave the row queued for the next pass; the capacity was the only
			// blocker, so this is not a claim failure that mutates state.
			return DispatchResult{}, nil, capacityErr
		}
		return DispatchResult{}, nil, fmt.Errorf("%w: %s", ErrStartBlocked, reason)
	}
	// Legacy rows may predate the instruction insert; this is a no-op for rows
	// created by 00016.
	if _, _, err := ensureInitialInstructionTx(ctx, tx, workspaceID, sessionID, task.Title, task.Description); err != nil {
		return DispatchResult{}, nil, err
	}
	updated, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		return DispatchResult{}, nil, err
	}
	pb, err := taskRowToProto(ctx, tx, workspaceID, updated)
	if err != nil {
		return DispatchResult{}, nil, err
	}
	result := DispatchResult{SessionID: sessionID, TaskID: taskID, DeviceID: &dev, Status: "active"}
	if deadline != nil {
		s := deadline.UTC().Format(time.RFC3339Nano)
		result.DeadlineAt = &s
	}
	return result, []PendingBoardEvent{taskGraphTaskUpsertedBoardEvent(pb)}, nil
}

// DispatchQueued claims queued sessions for one workspace.
//
// The whole pass holds the workspace row lock, so free slots cannot change
// between listing and claiming. It claims at most the free slots, stops when the
// workspace is full, and never claims a row only to roll it back: a capacity
// miss is reported as a DispatchFailure and leaves the row untouched. All claims
// share the pass transaction; events are published only after it commits.
func (s *TaskGraphService) DispatchQueued(ctx context.Context, workspaceID uuid.UUID, limit int) (DispatchReport, error) {
	report := DispatchReport{}
	var events []PendingBoardEvent
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Canonical order and the serialization point for concurrent passes and
		// online starts.
		if err := lockWorkspaceForSessionStartTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		capacity, _, err := readSessionStartCapacityTx(ctx, tx, workspaceID, nil, uuid.Nil)
		if err != nil {
			return err
		}
		free := capacity.workspaceFree()

		rows, err := db.New(tx).DepsListDispatchableQueuedSessions(ctx, db.DepsListDispatchableQueuedSessionsParams{WorkspaceID: pgUUID(workspaceID), RowLimit: int32(taskGraphQueueLimit(limit))})
		if err != nil {
			return err
		}
		report.Backlog = len(rows)
		if s.queueObserver != nil {
			s.queueObserver(ctx, "session_dispatch", "queued", int64(len(rows)))
		}

		processed := 0
		for _, row := range rows {
			if free <= 0 {
				break
			}
			sessionID := uuidFromPG(row.SessionID)
			taskID := uuidFromPG(row.TaskID)
			processed++
			res, evts, claimErr := s.ClaimQueuedTaskTx(ctx, tx, workspaceID, sessionID)
			if claimErr != nil {
				report.Failures = append(report.Failures, DispatchFailure{SessionID: sessionID, TaskID: taskID, Reason: claimErr.Error()})
				var capacityErr *sessionCapacityError
				if errors.As(claimErr, &capacityErr) {
					// The row stays queued. A full workspace ends the pass; a full
					// device only skips this row so another device may still start.
					if capacityErr.Reason == "workspace_concurrency_reached" {
						break
					}
					continue
				}
				continue
			}
			report.Claimed = append(report.Claimed, res)
			events = append(events, evts...)
			free--
		}
		if free <= 0 && processed < len(rows) {
			// The remaining rows stay queued because the pass filled every slot;
			// record one reason so operators see why the backlog did not drain.
			row := rows[processed]
			report.Failures = append(report.Failures, DispatchFailure{
				SessionID: uuidFromPG(row.SessionID),
				TaskID:    uuidFromPG(row.TaskID),
				Reason:    (&sessionCapacityError{Reason: "workspace_concurrency_reached", WorkspaceLimit: capacity.WorkspaceLimit}).Error(),
			})
		}

		// Task-less child sessions created by session_create share the queue but
		// are not covered by DepsListDispatchableQueuedSessions (which joins
		// tasks). Start them on an online execute device once it reconnects.
		if free <= 0 {
			return nil
		}
		childRows, err := tx.Query(ctx, `
			SELECT s.id, s.device_id
			FROM sessions s
			JOIN devices d ON d.id = s.device_id
			JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = s.workspace_id
			WHERE s.workspace_id = $1
			  AND s.status = 'queued'
			  AND s.task_id IS NULL
			  AND d.status IN ('online', 'busy')
			  AND dw.access_mode = 'execute'
			ORDER BY s.created_at ASC, s.id ASC
			LIMIT $2
			FOR UPDATE OF s SKIP LOCKED`,
			workspaceID, taskGraphQueueLimit(limit),
		)
		if err != nil {
			return err
		}
		type queuedChild struct {
			sessionID uuid.UUID
			deviceID  uuid.UUID
		}
		children := make([]queuedChild, 0, 8)
		for childRows.Next() {
			var sid, did pgtype.UUID
			if err := childRows.Scan(&sid, &did); err != nil {
				childRows.Close()
				return err
			}
			children = append(children, queuedChild{sessionID: uuidFromPG(sid), deviceID: uuidFromPG(did)})
		}
		childRows.Close()
		if err := childRows.Err(); err != nil {
			return err
		}
		for _, child := range children {
			if free <= 0 {
				break
			}
			claimed, capErr, err := s.claimQueuedChildSessionTx(ctx, tx, workspaceID, child.sessionID, child.deviceID)
			if err != nil {
				return err
			}
			if capErr != nil {
				report.Failures = append(report.Failures, DispatchFailure{SessionID: child.sessionID, Reason: capErr.Error()})
				if capErr.Reason == "workspace_concurrency_reached" {
					break
				}
				continue
			}
			if !claimed {
				continue
			}
			dev := child.deviceID
			report.Claimed = append(report.Claimed, DispatchResult{
				SessionID: child.sessionID,
				DeviceID:  &dev,
				Status:    "active",
			})
			free--
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	s.publishDepsEvents(ctx, workspaceID, events)
	return report, nil
}

// claimQueuedChildSessionTx starts one task-less queued child session after the
// capacity gate admits it. The update and admission share the pass transaction,
// so the child cannot exceed the workspace or device ceiling.
func (s *TaskGraphService) claimQueuedChildSessionTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID, sessionID, deviceID uuid.UUID,
) (bool, *sessionCapacityError, error) {
	_, capErr, err := admitSessionStartTx(ctx, tx, workspaceID, sessionID, &deviceID)
	if err != nil {
		return false, nil, err
	}
	if capErr != nil {
		return false, capErr, nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE sessions
		SET status = 'active',
		    execution_started_at = COALESCE(execution_started_at, clock_timestamp()),
		    execution_deadline_at = clock_timestamp() + interval '300 seconds'
		WHERE id = $1 AND workspace_id = $2 AND status = 'queued'`,
		sessionID, workspaceID,
	)
	if err != nil {
		return false, nil, err
	}
	return tag.RowsAffected() > 0, nil, nil
}

// DispatchAllQueued dispatches queued sessions across every workspace that has
// at least one. The workspace scan runs in a system tx (rls_mode=system) so it
// can never be widened by request input; each workspace then dispatches in its
// own system tx. A failing workspace is recorded and does not stop the others.
func (s *TaskGraphService) DispatchAllQueued(ctx context.Context, limit int) (DispatchReport, error) {
	report := DispatchReport{}
	var workspaceIDs []uuid.UUID
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := db.New(tx).DepsListQueuedSessionWorkspaces(ctx)
		if err != nil {
			return err
		}
		workspaceIDs = make([]uuid.UUID, 0, len(rows))
		for _, id := range rows {
			workspaceIDs = append(workspaceIDs, uuidFromPG(id))
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	var errs []error
	for _, workspaceID := range workspaceIDs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		sub, err := s.DispatchQueued(ctx, workspaceID, limit)
		report.Claimed = append(report.Claimed, sub.Claimed...)
		report.Failures = append(report.Failures, sub.Failures...)
		report.Backlog += sub.Backlog
		if err != nil {
			errs = append(errs, fmt.Errorf("workspace %s: %w", workspaceID, err))
		}
	}
	if s.queueObserver != nil && len(workspaceIDs) > 1 {
		s.queueObserver(ctx, "session_dispatch", "queued", int64(report.Backlog))
	}
	return report, errors.Join(errs...)
}

func taskGraphResolveRoute(ctx context.Context, q *db.Queries, workspaceID uuid.UUID, task taskRow, req StartRequest) (DeviceRoute, error) {
	route := DeviceRoute{TaskID: task.ID, Workspace: workspaceID}
	worktreeID := task.WorktreeID
	if req.WorktreeID != nil {
		worktreeID = req.WorktreeID
	}
	preferred := task.PreferredDeviceID
	if req.PreferredDeviceID != nil {
		preferred = req.PreferredDeviceID
	}
	if worktreeID != nil {
		host, err := q.DepsGetWorktreeHost(ctx, db.DepsGetWorktreeHostParams{ID: pgUUID(*worktreeID), WorkspaceID: pgUUID(workspaceID)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return DeviceRoute{}, fmt.Errorf("%w: worktree %s", ErrDeviceNotEligible, worktreeID)
			}
			return DeviceRoute{}, err
		}
		if host.AccessMode == nil || *host.AccessMode != "execute" {
			return DeviceRoute{}, ErrDeviceNotEligible
		}
		id := uuidFromPG(host.DeviceID)
		route.DeviceID, route.Source = &id, DeviceSourceWorktree
		route.Online = IsDeviceOnline(host.DeviceStatus)
		if !route.Online {
			route.Reason = "device_offline"
		}
		return route, nil
	}
	if preferred != nil {
		access, err := q.DepsGetDeviceAccess(ctx, db.DepsGetDeviceAccessParams{ID: pgUUID(*preferred), WorkspaceID: pgUUID(workspaceID)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return DeviceRoute{}, fmt.Errorf("%w: device %s", ErrDeviceNotEligible, preferred)
			}
			return DeviceRoute{}, err
		}
		if access.AccessMode != "execute" || access.Status == "revoked" {
			return DeviceRoute{}, ErrDeviceNotEligible
		}
		id := uuidFromPG(access.ID)
		route.DeviceID, route.Source = &id, DeviceSourcePreferred
		route.Online = IsDeviceOnline(access.Status)
		if !route.Online {
			route.Reason = "device_offline"
		}
		return route, nil
	}
	devices, err := q.DepsListRoutableDevices(ctx, db.DepsListRoutableDevicesParams{WorkspaceID: pgUUID(workspaceID), RowLimit: 1})
	if err != nil {
		return DeviceRoute{}, err
	}
	if len(devices) == 0 {
		// No online execute device: queue on an offline execute device so the
		// background dispatcher can start it when that device reconnects.
		candidates, err := q.DepsListQueueCandidateDevices(ctx, db.DepsListQueueCandidateDevicesParams{WorkspaceID: pgUUID(workspaceID), RowLimit: 1})
		if err != nil {
			return DeviceRoute{}, err
		}
		if len(candidates) == 0 {
			return DeviceRoute{}, ErrNoEligibleDevice
		}
		id := uuidFromPG(candidates[0].ID)
		return DeviceRoute{TaskID: task.ID, Workspace: workspaceID, DeviceID: &id, Source: DeviceSourceAuto, Reason: "device_offline"}, nil
	}
	id := uuidFromPG(devices[0].ID)
	route.DeviceID, route.Source, route.Online = &id, DeviceSourceAuto, true
	return route, nil
}

func (s *TaskGraphService) queueTaskTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID uuid.UUID, task taskRow, route DeviceRoute, req StartRequest, actor BoardActor) (StartRoute, []PendingBoardEvent, error) {
	worktreeID := task.WorktreeID
	if req.WorktreeID != nil {
		worktreeID = req.WorktreeID
	}
	if existing, err := q.DepsGetQueuedSessionForTask(ctx, db.DepsGetQueuedSessionForTaskParams{WorkspaceID: pgUUID(workspaceID), TaskID: pgUUID(task.ID)}); err == nil {
		id := uuidFromPG(existing.ID)
		var events []PendingBoardEvent
		// Legacy queued rows created before 00016 get their instruction backfilled
		// once; the deterministic ids make every later start a no-op.
		if instr, inserted, instrErr := ensureInitialInstructionTx(ctx, tx, workspaceID, id, task.Title, task.Description); instrErr != nil {
			return StartRoute{}, nil, instrErr
		} else if inserted {
			events = append(events, instructionPendingEvent(instr))
		}
		return StartRoute{TaskID: task.ID, DeviceID: route.DeviceID, WorktreeID: worktreeID, Source: route.Source, Queued: true, SessionID: &id, Reason: route.Reason, Reused: true}, events, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return StartRoute{}, nil, err
	}
	agentID, budget, err := s.resolveQueueAgentTx(ctx, q, workspaceID, task, req)
	if err != nil {
		return StartRoute{}, nil, err
	}
	if req.MaxBudgetUSD != nil {
		amt, err := protocol.ParseUSD(strings.TrimSpace(*req.MaxBudgetUSD))
		if err != nil || amt <= 0 {
			return StartRoute{}, nil, fmt.Errorf("%w: invalid max_budget_usd", ErrStartBlocked)
		}
		budget = amt.ToPGNumeric()
	}
	sessionID := connectx.NewUUIDv7()
	row, err := q.DepsInsertQueuedSession(ctx, db.DepsInsertQueuedSessionParams{
		ID: pgUUID(sessionID), WorkspaceID: pgUUID(workspaceID), WorktreeID: nullableUUIDPtr(worktreeID),
		AgentID: pgUUID(agentID), DeviceID: nullableUUIDPtr(route.DeviceID), TaskID: pgUUID(task.ID),
		Title: task.Title, MaxBudgetUsd: budget, CreatedByUserID: nullableUUID(actor.UserID),
	})
	if err != nil {
		return StartRoute{}, nil, err
	}
	instr := buildInitialInstruction(sessionID, task.Title, task.Description)
	if _, err := insertInitialInstructionTx(ctx, tx, workspaceID, instr); err != nil {
		return StartRoute{}, nil, err
	}
	ev, _, err := insertTaskEventTx(ctx, tx, workspaceID, task.ID, actor,
		taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED, nil, nil,
		taskGraphPayload(map[string]any{
			"kind": TaskGraphEventKindSessionQueued, "task_id": task.ID.String(), "session_id": uuidFromPG(row.ID).String(),
			"device_id": uuidPtrToString(route.DeviceID), "reason": route.Reason,
		}))
	if err != nil {
		return StartRoute{}, nil, err
	}
	id := uuidFromPG(row.ID)
	return StartRoute{TaskID: task.ID, DeviceID: route.DeviceID, WorktreeID: worktreeID, Source: route.Source, Queued: true, SessionID: &id, Reason: route.Reason},
		[]PendingBoardEvent{taskGraphTaskEventBoardEvent(ev), instructionPendingEvent(&instr)}, nil
}

func (s *TaskGraphService) resolveQueueAgentTx(ctx context.Context, q *db.Queries, workspaceID uuid.UUID, task taskRow, req StartRequest) (uuid.UUID, pgtype.Numeric, error) {
	var row db.DepsGetAgentRow
	var err error
	switch {
	case req.AgentID != nil:
		row, err = q.DepsGetAgent(ctx, db.DepsGetAgentParams{ID: pgUUID(*req.AgentID), WorkspaceID: pgUUID(workspaceID)})
	case task.AssigneeAgentID != nil:
		row, err = q.DepsGetAgent(ctx, db.DepsGetAgentParams{ID: pgUUID(*task.AssigneeAgentID), WorkspaceID: pgUUID(workspaceID)})
	default:
		var def db.DepsGetDefaultAgentRow
		def, err = q.DepsGetDefaultAgent(ctx, pgUUID(workspaceID))
		if err == nil {
			row = db.DepsGetAgentRow{ID: def.ID, DefaultBudgetUsd: def.DefaultBudgetUsd}
		}
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, pgtype.Numeric{}, ErrNoAgentAvailable
		}
		return uuid.Nil, pgtype.Numeric{}, err
	}
	return uuidFromPG(row.ID), row.DefaultBudgetUsd, nil
}

func taskGraphQueueLimit(limit int) int {
	if limit <= 0 {
		return defaultDepsQueueLimit
	}
	if limit > maxDepsQueueLimit {
		return maxDepsQueueLimit
	}
	return limit
}
