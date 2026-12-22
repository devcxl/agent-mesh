package taskboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ---------------------------------------------------------------------------
// Unified task session start
//
// Online StartTaskSession, offline queued creation and queued dispatch all use
// the same primitives so capacity, reuse and the first user instruction behave
// identically whichever entry point created the session.
//
// Canonical lock order (see StartTaskSessionTx and ClaimQueuedTaskTx):
//
//	workspace -> open session -> task
//
// The open session is locked before the task because a finishing node takes
// session -> worktree -> task; the reverse order would deadlock.
//
// Admission itself is enforced by session_start_admit /
// session_execution_claim_guarded inside PostgreSQL, so a caller cannot exceed
// workspaces.max_concurrent_sessions or devices.max_concurrent_sessions by
// racing another start/promote.
// ---------------------------------------------------------------------------

const (
	// maxInitialInstructionBytes bounds the task description persisted as the
	// first user message. It mirrors the public append text cap.
	maxInitialInstructionBytes = 256 << 10
)

// openTaskSessionStatuses are the non-terminal states that keep a task "open".
// At most one row per task may be in any of them (uq_sessions_open_task).
var openTaskSessionStatuses = []string{
	"queued", "active", "waiting_approval", "paused", "waiting_input",
}

// sessionInstructionNamespace makes the first message/block ids deterministic
// per session. Replays and new idempotency keys therefore cannot duplicate the
// persisted instruction.
var sessionInstructionNamespace = uuid.MustParse("2f8a3c1e-4b5d-4e6f-8a9b-0c1d2e3f4a5b")

// ErrSessionCapacityReached marks a start/promote that failed only because the
// workspace or device concurrency ceiling is full. Callers leave the row queued
// and surface the reason instead of mutating it.
var ErrSessionCapacityReached = errors.New("orchestrator: session concurrency limit reached")

// ErrTaskAlreadyOpen means a non-terminal session exists for the task and the
// caller must reuse it rather than create another row.
var ErrTaskAlreadyOpen = errors.New("orchestrator: task already has an open session")

type sessionStartCapacity struct {
	WorkspaceActive int32
	WorkspaceLimit  int32
	DeviceActive    int32
	DeviceLimit     int32
}

func (c sessionStartCapacity) workspaceFree() int {
	return int(c.WorkspaceLimit - c.WorkspaceActive)
}

// openTaskSession is the single non-terminal session row for a task.
type openTaskSession struct {
	ID         uuid.UUID
	Status     string
	DeviceID   *uuid.UUID
	WorktreeID *uuid.UUID
	DeadlineAt *time.Time
}

// getOpenTaskSessionForUpdateTx returns the task's open session, if any. The
// caller must already hold the workspace lock; the row is locked so a concurrent
// dispatch or start cannot promote it underneath this transaction.
func getOpenTaskSessionForUpdateTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID) (*openTaskSession, error) {
	var (
		id         uuid.UUID
		status     string
		deviceID   *uuid.UUID
		worktreeID *uuid.UUID
		deadlineAt *time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT id, status, device_id, worktree_id, execution_deadline_at
		FROM sessions
		WHERE workspace_id = $1
		  AND task_id = $2
		  AND status = ANY($3::varchar[])
		ORDER BY created_at ASC, id ASC
		LIMIT 1
		FOR UPDATE`,
		workspaceID, taskID, openTaskSessionStatuses,
	).Scan(&id, &status, &deviceID, &worktreeID, &deadlineAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &openTaskSession{ID: id, Status: status, DeviceID: deviceID, WorktreeID: worktreeID, DeadlineAt: deadlineAt}, nil
}

// readSessionStartCapacityTx locks the workspace (and device, when supplied) and
// reports the current active counts. It is used for dispatch passes that need to
// know how many slots are free before listing work; the authoritative check for
// one claim still happens inside session_execution_claim_guarded.
func readSessionStartCapacityTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	deviceID *uuid.UUID,
	excludeSessionID uuid.UUID,
) (sessionStartCapacity, bool, error) {
	cap, capErr, err := admitSessionStartTx(ctx, tx, workspaceID, excludeSessionID, deviceID)
	if err != nil {
		return sessionStartCapacity{}, false, err
	}
	return cap, capErr == nil, nil
}

// admitSessionStartTx locks the workspace/device and reports whether one more
// session may start. A capacity miss is returned as a typed error so callers can
// leave the row untouched and surface a reason; any other rejection is a hard
// error.
func admitSessionStartTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID, excludeSessionID uuid.UUID,
	deviceID *uuid.UUID,
) (sessionStartCapacity, *sessionCapacityError, error) {
	var (
		cap      sessionStartCapacity
		admitted bool
		reason   string
	)
	if err := tx.QueryRow(ctx, `
		SELECT admitted, reason, workspace_active, workspace_limit, device_active, device_limit
		FROM session_start_admit($1::uuid, $2::uuid, $3::uuid)`,
		workspaceID, excludeSessionID, deviceID,
	).Scan(&admitted, &reason, &cap.WorkspaceActive, &cap.WorkspaceLimit, &cap.DeviceActive, &cap.DeviceLimit); err != nil {
		return sessionStartCapacity{}, nil, err
	}
	if admitted {
		return cap, nil, nil
	}
	switch reason {
	case "workspace_concurrency_reached", "device_concurrency_reached":
		return cap, &sessionCapacityError{
			Reason:          reason,
			WorkspaceActive: cap.WorkspaceActive,
			WorkspaceLimit:  cap.WorkspaceLimit,
			DeviceActive:    cap.DeviceActive,
			DeviceLimit:     cap.DeviceLimit,
		}, nil
	default:
		return cap, nil, fmt.Errorf("session_start_admit: %s", reason)
	}
}

// sessionCapacityError describes a claim blocked by the workspace/device
// ceiling. It deliberately does not mutate the queued row.
type sessionCapacityError struct {
	Reason          string
	WorkspaceActive int32
	WorkspaceLimit  int32
	DeviceActive    int32
	DeviceLimit     int32
}

func (e *sessionCapacityError) Error() string {
	switch e.Reason {
	case "device_concurrency_reached":
		return fmt.Sprintf("%s: device concurrency limit reached (max_concurrent_sessions=%d)", ErrSessionCapacityReached, e.DeviceLimit)
	default:
		return fmt.Sprintf("%s: workspace concurrency limit reached (max_concurrent_sessions=%d)", ErrSessionCapacityReached, e.WorkspaceLimit)
	}
}

func (e *sessionCapacityError) Unwrap() error { return ErrSessionCapacityReached }

// initialInstruction is the deterministic first user message of a session.
type initialInstruction struct {
	SessionID uuid.UUID
	MessageID uuid.UUID
	BlockID   uuid.UUID
	Content   string
}

// buildInitialInstruction redacts and bounds the task description (falling back
// to the title), then derives stable ids from the session id.
func buildInitialInstruction(sessionID uuid.UUID, title string, description *string) initialInstruction {
	content := ""
	if description != nil && strings.TrimSpace(*description) != "" {
		content = *description
	} else {
		content = title
	}

	content, _ = protocol.DefaultRedactor.RedactText(content)
	content = boundInitialInstruction(content)
	if strings.TrimSpace(content) == "" && strings.TrimSpace(title) != "" {
		// A description that redacts to nothing would leave the node with an
		// empty turn; fall back to the title so the run is still meaningful.
		content, _ = protocol.DefaultRedactor.RedactText(title)
		content = boundInitialInstruction(content)
	}

	return initialInstruction{
		SessionID: sessionID,
		MessageID: uuid.NewSHA1(sessionInstructionNamespace, []byte("message:"+sessionID.String())),
		BlockID:   uuid.NewSHA1(sessionInstructionNamespace, []byte("block:"+sessionID.String())),
		Content:   content,
	}
}

func boundInitialInstruction(content string) string {
	if len(content) <= maxInitialInstructionBytes {
		return content
	}
	cut := content[:maxInitialInstructionBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// insertInitialInstructionTx persists the first user message and text block and
// points sessions.head_message_id at it. Ids are deterministic, so replaying the
// same session (new idempotency key, queued dispatch) is a no-op. It never sets
// pending_turn_at: the initial instruction is not a follow-up.
func insertInitialInstructionTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, in initialInstruction) (bool, error) {
	var messageInserted bool
	if err := tx.QueryRow(ctx, `
		INSERT INTO messages (id, session_id, workspace_id, parent_id, role, status)
		VALUES ($1, $2, $3, NULL, 'user', 'completed')
		ON CONFLICT (id) DO NOTHING
		RETURNING true`,
		in.MessageID, in.SessionID, workspaceID,
	).Scan(&messageInserted); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		messageInserted = false
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, content)
		VALUES ($1, $2, $3, $4, 0, 'text', $5)
		ON CONFLICT (id) DO NOTHING`,
		in.BlockID, in.MessageID, in.SessionID, workspaceID, in.Content,
	); err != nil {
		return false, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE sessions
		SET head_message_id = $2,
		    updated_at = clock_timestamp()
		WHERE id = $1
		  AND (head_message_id IS NULL OR head_message_id = $2)`,
		in.SessionID, in.MessageID,
	); err != nil {
		return false, err
	}
	return messageInserted, nil
}

// ensureInitialInstructionTx backfills the first message for sessions created
// before 00016 (legacy queued rows) without duplicating it on later passes.
func ensureInitialInstructionTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	sessionID uuid.UUID,
	title string,
	description *string,
) (*initialInstruction, bool, error) {
	in := buildInitialInstruction(sessionID, title, description)
	inserted, err := insertInitialInstructionTx(ctx, tx, workspaceID, in)
	if err != nil {
		return nil, false, err
	}
	return &in, inserted, nil
}

// instructionPendingEvent asks the board publisher to emit the persisted user
// message after the transaction commits. It carries no task-board payload.
func instructionPendingEvent(in *initialInstruction) PendingBoardEvent {
	if in == nil {
		return PendingBoardEvent{}
	}
	return PendingBoardEvent{Instruction: &SessionInstruction{
		SessionID: in.SessionID,
		MessageID: in.MessageID,
		Content:   in.Content,
	}}
}

// SessionInstruction is the post-commit payload for the first user message.
type SessionInstruction struct {
	SessionID uuid.UUID
	MessageID uuid.UUID
	Content   string
}

// claimTaskSessionGuardedTx calls the database-guarded claim. A capacity failure
// leaves the session row untouched (a queued row stays queued).
func claimTaskSessionGuardedTx(
	ctx context.Context,
	tx pgx.Tx,
	taskID, sessionID uuid.UUID,
	deviceID *uuid.UUID,
	timeoutSeconds int32,
) (bool, *time.Time, string, *sessionCapacityError, error) {
	var (
		claimed     bool
		claimedTask uuid.UUID
		deadline    *time.Time
		reason      string
		cap         sessionStartCapacity
	)
	err := tx.QueryRow(ctx, `
		SELECT claimed, task_id, execution_deadline_at, reason,
		       workspace_active, workspace_limit, device_active, device_limit
		FROM session_execution_claim_guarded($1::uuid, $2::uuid, $3::uuid, $4::integer)`,
		taskID, sessionID, deviceID, timeoutSeconds,
	).Scan(&claimed, &claimedTask, &deadline, &reason,
		&cap.WorkspaceActive, &cap.WorkspaceLimit, &cap.DeviceActive, &cap.DeviceLimit)
	if err != nil {
		return false, nil, "", nil, err
	}
	if claimed {
		return true, deadline, reason, nil, nil
	}
	if reason == "workspace_concurrency_reached" || reason == "device_concurrency_reached" {
		return false, nil, reason, &sessionCapacityError{
			Reason:          reason,
			WorkspaceActive: cap.WorkspaceActive,
			WorkspaceLimit:  cap.WorkspaceLimit,
			DeviceActive:    cap.DeviceActive,
			DeviceLimit:     cap.DeviceLimit,
		}, nil
	}
	return false, nil, reason, nil, nil
}

// allowedToPromoteQueuedTx re-checks dependencies before a queued session is
// promoted by a repeated online start. Dispatch performs the same check.
func (s *TaskGraphService) allowedToPromoteQueuedTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID) (bool, string, error) {
	q := db.New(tx)
	taskRow, err := taskGraphGetTask(ctx, q, workspaceID, taskID)
	if err != nil {
		return false, "", err
	}
	elig, err := taskGraphBuildEligibility(ctx, q, taskRow)
	if err != nil {
		return false, "", err
	}
	if elig.Archived {
		return false, "task_archived", nil
	}
	if !elig.Allowed {
		return false, elig.Reason, nil
	}
	return true, "", nil
}

// deviceCanExecuteTx reports whether a device is online/busy and has execute
// access to the workspace.
func deviceCanExecuteTx(ctx context.Context, tx pgx.Tx, workspaceID, deviceID uuid.UUID) (bool, error) {
	var accessMode, status string
	err := tx.QueryRow(ctx, `
		SELECT dw.access_mode, d.status
		FROM devices d
		JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = $2
		WHERE d.id = $1`,
		deviceID, workspaceID,
	).Scan(&accessMode, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return accessMode == "execute" && IsDeviceOnline(status), nil
}

// reuseOpenTaskSessionTx returns the task's existing open session instead of
// creating a second row. A queued session is promoted in place when its target
// device is online and capacity still allows it; otherwise it stays queued and
// the response says so. The dispatcher will claim it later.
func (s *BoardService) reuseOpenTaskSessionTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	open *openTaskSession,
	task taskRow,
	idemKey string,
) (*taskv1.StartTaskSessionResponse, []PendingBoardEvent, error) {
	var pending []PendingBoardEvent

	status := open.Status
	deadlineAt := open.DeadlineAt

	if status == "queued" {
		promote := open.DeviceID != nil
		promoteReason := ""
		if !promote {
			promoteReason = "device_offline"
		}
		if promote && s.deps != nil {
			allowed, reason, err := s.deps.allowedToPromoteQueuedTx(ctx, tx, workspaceID, task.ID)
			if err != nil {
				return nil, nil, err
			}
			if !allowed {
				promote, promoteReason = false, reason
			}
		}
		if promote {
			ok, err := deviceCanExecuteTx(ctx, tx, workspaceID, *open.DeviceID)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				promote, promoteReason = false, "device_offline"
			}
		}
		if promote {
			claimed, deadline, reason, capacityErr, err := claimTaskSessionGuardedTx(
				ctx, tx, task.ID, open.ID, open.DeviceID, defaultSessionTimeoutSeconds)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case claimed:
				status = "active"
				deadlineAt = deadline
			case capacityErr != nil:
				// Keep the queued row; surface why it did not start.
				promoteReason = capacityErr.Reason
			case reason == "task_busy":
				return nil, nil, connect.NewError(connect.CodeAlreadyExists, ErrTaskAlreadyOpen)
			case reason == "task_archived":
				return nil, nil, connect.NewError(connect.CodeFailedPrecondition, ErrTaskArchived)
			case reason == "session_not_found", reason == "session_terminal":
				// The row disappeared/terminated between the open-session query
				// and the claim; report a conflict so the caller can retry.
				return nil, nil, connect.NewError(connect.CodeAborted, errors.New("task session changed during start"))
			default:
				promoteReason = reason
			}
		}

		if status == "queued" {
			if promoteReason == "" {
				promoteReason = "device_offline"
			}
			if instr, inserted, err := ensureInitialInstructionTx(ctx, tx, workspaceID, open.ID, task.Title, task.Description); err != nil {
				return nil, nil, err
			} else if inserted {
				pending = append(pending, instructionPendingEvent(instr))
			}
			pbTask, err := taskRowToProto(ctx, tx, workspaceID, task)
			if err != nil {
				return nil, nil, err
			}
			resp := buildQueuedSessionResponse(open.ID, promoteReason, pbTask, open.WorktreeID, open.DeviceID)
			resp.Reused = true
			resp.ExistingSessionId = open.ID.String()
			if idemKey != "" {
				if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
					return nil, nil, err
				}
			}
			return resp, pending, nil
		}
	}

	if instr, inserted, err := ensureInitialInstructionTx(ctx, tx, workspaceID, open.ID, task.Title, task.Description); err != nil {
		return nil, nil, err
	} else if inserted {
		pending = append(pending, instructionPendingEvent(instr))
	}

	cur, events, err := s.applyAutoMoveOnSessionStartTx(ctx, tx, workspaceID, task)
	if err != nil {
		return nil, nil, err
	}
	pending = append(pending, events...)

	pbTask, err := taskRowToProto(ctx, tx, workspaceID, cur)
	if err != nil {
		return nil, nil, err
	}
	resp := buildStartSessionResponse(open.ID, status, pbTask, deadlineAt, open.WorktreeID, open.DeviceID)
	resp.Reused = true
	resp.ExistingSessionId = open.ID.String()
	if idemKey != "" {
		if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
			return nil, nil, err
		}
	}
	return resp, pending, nil
}

// applyAutoMoveOnSessionStartTx moves the task to the board's active column when
// the automation policy asks for it. It returns the refreshed task row.
func (s *BoardService) applyAutoMoveOnSessionStartTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, cur taskRow) (taskRow, []PendingBoardEvent, error) {
	automation, err := getBoardAutomationTx(ctx, tx, cur.BoardID)
	if err != nil {
		return cur, nil, err
	}
	if !automation.shouldAutoMoveOnSessionStart() {
		return cur, nil, nil
	}
	var activeColID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT id FROM task_columns
		WHERE board_id = $1 AND category = 'active'
		ORDER BY position ASC, id ASC
		LIMIT 1`,
		cur.BoardID,
	).Scan(&activeColID)
	if errors.Is(err, pgx.ErrNoRows) {
		return cur, nil, nil
	}
	if err != nil {
		return cur, nil, err
	}
	if activeColID == cur.ColumnID {
		return cur, nil, nil
	}
	_, events, err := s.moveTaskCoreTx(ctx, tx, SystemActor(), workspaceID, cur, activeColID, "", false, false)
	if err != nil {
		return cur, nil, err
	}
	updated, err := getTaskForUpdateTx(ctx, tx, workspaceID, cur.ID)
	if err != nil {
		return cur, events, err
	}
	return updated, events, nil
}

// insertStartedTaskSessionTx inserts a new task-bound session, persists the
// deterministic first user message and claims execution. Capacity is enforced by
// the guarded claim, so a full workspace/device rolls the insert back instead of
// leaving a second open row.
func insertStartedTaskSessionTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	taskID uuid.UUID,
	deviceID *uuid.UUID,
	agentID uuid.UUID,
	worktreeID *uuid.UUID,
	title string,
	budget pgtype.Numeric,
	createdByUserID *uuid.UUID,
	description *string,
) (uuid.UUID, *initialInstruction, *time.Time, error) {
	sessionID := connectx.NewUUIDv7()
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (
			id, workspace_id, worktree_id, agent_id, device_id,
			title, max_budget_usd, status, created_by_user_id, session_depth, call_chain
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, 'active', $8, 0, '{}'
		)`,
		sessionID, workspaceID, worktreeID, agentID, deviceID,
		title, budget, createdByUserID,
	); err != nil {
		return uuid.Nil, nil, nil, err
	}

	instr := buildInitialInstruction(sessionID, title, description)
	if _, err := insertInitialInstructionTx(ctx, tx, workspaceID, instr); err != nil {
		return uuid.Nil, nil, nil, err
	}

	claimed, deadline, reason, capacityErr, err := claimTaskSessionGuardedTx(
		ctx, tx, taskID, sessionID, deviceID, defaultSessionTimeoutSeconds)
	if err != nil {
		return uuid.Nil, nil, nil, err
	}
	if !claimed {
		if capacityErr != nil {
			return uuid.Nil, nil, nil, connect.NewError(connect.CodeFailedPrecondition, capacityErr)
		}
		switch reason {
		case "task_busy":
			return uuid.Nil, nil, nil, connect.NewError(connect.CodeAlreadyExists, errors.New("task already has an active session"))
		case "task_archived":
			return uuid.Nil, nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("task is archived"))
		default:
			return uuid.Nil, nil, nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("session_execution_claim rejected: %s", reason))
		}
	}
	return sessionID, &instr, deadline, nil
}
