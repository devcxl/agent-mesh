package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const MaxSessionDepth int16 = 5

var (
	ErrSessionDepthExceeded = errors.New("builtin: session_depth exceeds maximum of 5")
	ErrCyclicCallChain      = errors.New("builtin: cyclic session call_chain detected")
	ErrBudgetExceeded       = errors.New("builtin: session budget bounds exceeded")
)

func (e *Executor) registerSessionHandlers() {
	e.RegisterHandlerFunc("session_list", handleSessionList)
	e.RegisterHandlerFunc("session_create", handleSessionCreate)
	e.RegisterHandlerFunc("session_cancel", handleSessionCancel)
}

// ValidateChildSessionLineage enforces session_depth <= 5 and an acyclic call_chain
// for a newly created child session under parentID.
func ValidateChildSessionLineage(parentID uuid.UUID, parentDepth int16, parentCallChain []uuid.UUID) (int16, []uuid.UUID, error) {
	if parentID == uuid.Nil {
		return 0, nil, errors.New("builtin: parent session id must not be nil")
	}
	if parentDepth < 0 || parentDepth >= MaxSessionDepth {
		return 0, nil, fmt.Errorf("%w: parent depth=%d", ErrSessionDepthExceeded, parentDepth)
	}
	seen := make(map[uuid.UUID]struct{}, len(parentCallChain)+1)
	for _, id := range parentCallChain {
		if id == uuid.Nil {
			return 0, nil, fmt.Errorf("%w: nil UUID in call_chain", ErrCyclicCallChain)
		}
		if id == parentID {
			return 0, nil, fmt.Errorf("%w: parent %s already in call_chain", ErrCyclicCallChain, parentID)
		}
		if _, dup := seen[id]; dup {
			return 0, nil, fmt.Errorf("%w: duplicate session %s in call_chain", ErrCyclicCallChain, id)
		}
		seen[id] = struct{}{}
	}
	nextChain := make([]uuid.UUID, len(parentCallChain)+1)
	copy(nextChain, parentCallChain)
	nextChain[len(parentCallChain)] = parentID
	return parentDepth + 1, nextChain, nil
}

// ValidateSessionBudgetBounds verifies child session budget fits within parent remaining budget
// and optional workspace monthly budget using fixed-point USDAmount arithmetic.
func ValidateSessionBudgetBounds(
	parentSpent protocol.USDAmount,
	parentReserved protocol.USDAmount,
	parentMax protocol.USDAmount,
	requested protocol.USDAmount,
	wsPeriodSpent protocol.USDAmount,
	wsMonthlyMax *protocol.USDAmount,
) error {
	if requested <= 0 {
		return fmt.Errorf("%w: requested budget must be positive", ErrBudgetExceeded)
	}
	committed, err := parentSpent.Add(parentReserved)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBudgetExceeded, err)
	}
	totalParent, err := committed.Add(requested)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBudgetExceeded, err)
	}
	if totalParent > parentMax {
		return fmt.Errorf("%w: parent budget %s exceeded by committed %s + requested %s",
			ErrBudgetExceeded, parentMax.String(), committed.String(), requested.String())
	}
	if wsMonthlyMax != nil {
		totalWS, err := wsPeriodSpent.Add(requested)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrBudgetExceeded, err)
		}
		if totalWS > *wsMonthlyMax {
			return fmt.Errorf("%w: workspace monthly budget %s exceeded", ErrBudgetExceeded, wsMonthlyMax.String())
		}
	}
	return nil
}

// CanCancelDescendantSession reports whether callerSessionID is an ancestor of targetSessionID
// via targetCallChain (preventing cancelling self, parents, siblings, or unrelated sessions).
func CanCancelDescendantSession(callerSessionID, targetSessionID uuid.UUID, targetCallChain []uuid.UUID) bool {
	if callerSessionID == uuid.Nil || targetSessionID == uuid.Nil || callerSessionID == targetSessionID {
		return false
	}
	return slices.Contains(targetCallChain, callerSessionID)
}

type sessionView struct {
	ID                string    `json:"id"`
	WorkspaceID       string    `json:"workspace_id"`
	WorktreeID        string    `json:"worktree_id,omitempty"`
	AgentID           string    `json:"agent_id"`
	DeviceID          string    `json:"device_id,omitempty"`
	ParentSessionID   string    `json:"parent_session_id,omitempty"`
	TaskID            string    `json:"task_id,omitempty"`
	Title             string    `json:"title"`
	MaxBudgetUSD      string    `json:"max_budget_usd"`
	SpentUSD          string    `json:"spent_usd"`
	ReservedBudgetUSD string    `json:"reserved_budget_usd"`
	Status            string    `json:"status"`
	SessionDepth      int16     `json:"session_depth"`
	CallChain         []string  `json:"call_chain"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type sessionListArgs struct {
	Status          string `json:"status,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	TaskID          string `json:"task_id,omitempty"`
	PageSize        int32  `json:"page_size,omitempty"`
	PageToken       string `json:"page_token,omitempty"`
}

func handleSessionList(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	var args sessionListArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var statusFilter *string
	if s := strings.TrimSpace(args.Status); s != "" {
		statusFilter = &s
	}
	parentFilter, err := parseOptionalUUID(args.ParentSessionID, "parent_session_id")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	taskFilter, err := parseOptionalUUID(args.TaskID, "task_id")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	pageSize := int(args.PageSize)
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	offset, err := decodeSessionOffset(args.PageToken)
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	rows, err := hctx.Tx.Query(ctx, `
		SELECT
			id, workspace_id, worktree_id, agent_id, device_id, parent_session_id,
			task_id, title, max_budget_usd, spent_usd, reserved_budget_usd,
			status, session_depth, call_chain, created_at, updated_at
		FROM sessions
		WHERE workspace_id = $1
		  AND ($2::varchar IS NULL OR status = $2::varchar)
		  AND ($3::uuid IS NULL OR parent_session_id = $3::uuid)
		  AND ($4::uuid IS NULL OR task_id = $4::uuid)
		ORDER BY created_at DESC, id DESC
		LIMIT $5 OFFSET $6`,
		hctx.WorkspaceID, statusFilter, parentFilter, taskFilter, pageSize+1, offset,
	)
	if err != nil {
		return HandlerResult{}, err
	}
	defer rows.Close()

	var sessions []sessionView
	for rows.Next() {
		sv, err := scanSessionView(rows)
		if err != nil {
			return HandlerResult{}, err
		}
		sessions = append(sessions, sv)
	}
	if err := rows.Err(); err != nil {
		return HandlerResult{}, err
	}

	nextToken := ""
	if len(sessions) > pageSize {
		sessions = sessions[:pageSize]
		nextToken = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset + pageSize)))
	}

	raw, err := json.Marshal(map[string]any{
		"sessions":        sessions,
		"next_page_token": nextToken,
	})
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{ResultJSON: raw}, nil
}

type sessionCreateArgs struct {
	AgentID         string `json:"agent_id"`
	WorktreeID      string `json:"worktree_id,omitempty"`
	DeviceID        string `json:"device_id,omitempty"`
	Title           string `json:"title,omitempty"`
	ModelOverrideID string `json:"model_override_id,omitempty"`
	MaxBudgetUSD    string `json:"max_budget_usd,omitempty"`
}

func handleSessionCreate(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	var args sessionCreateArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	agentID, err := uuid.Parse(strings.TrimSpace(args.AgentID))
	if err != nil || agentID == uuid.Nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("valid agent_id is required"))
	}
	worktreeID, err := parseOptionalUUID(args.WorktreeID, "worktree_id")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	deviceID, err := parseOptionalUUID(args.DeviceID, "device_id")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	modelOverrideID, err := parseOptionalUUID(args.ModelOverrideID, "model_override_id")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	parent, err := lockSessionForExecutionTx(ctx, hctx.Tx, hctx.SessionID)
	if err != nil {
		return HandlerResult{}, err
	}
	nextDepth, nextChain, err := ValidateChildSessionLineage(parent.ID, parent.SessionDepth, parent.CallChain)
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeFailedPrecondition, err)
	}

	var agentDefaultBudget pgtype.Numeric
	err = hctx.Tx.QueryRow(ctx, `
		SELECT default_budget_usd
		FROM agents
		WHERE id = $1 AND (workspace_id IS NULL OR workspace_id = $2)`,
		agentID, hctx.WorkspaceID,
	).Scan(&agentDefaultBudget)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HandlerResult{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found in workspace"))
		}
		return HandlerResult{}, err
	}

	var requestedBudget protocol.USDAmount
	if rawBudget := strings.TrimSpace(args.MaxBudgetUSD); rawBudget != "" {
		parsed, err := protocol.ParseUSD(rawBudget)
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid max_budget_usd: %w", err))
		}
		requestedBudget = parsed
	} else {
		parsed, err := protocol.FromPGNumeric(agentDefaultBudget)
		if err != nil {
			return HandlerResult{}, err
		}
		requestedBudget = parsed
	}
	if requestedBudget <= 0 {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("max_budget_usd must be positive"))
	}

	parentSpent, err := protocol.FromPGNumeric(parent.SpentUSD)
	if err != nil {
		return HandlerResult{}, err
	}
	parentReserved, err := protocol.FromPGNumeric(parent.ReservedBudgetUSD)
	if err != nil {
		return HandlerResult{}, err
	}
	parentMax, err := protocol.FromPGNumeric(parent.MaxBudgetUSD)
	if err != nil {
		return HandlerResult{}, err
	}

	var wsMonthlyPG, wsPeriodSpentPG pgtype.Numeric
	if err := hctx.Tx.QueryRow(ctx, `
		SELECT monthly_budget_usd, budget_period_spent_usd
		FROM workspaces
		WHERE id = $1`,
		hctx.WorkspaceID,
	).Scan(&wsMonthlyPG, &wsPeriodSpentPG); err != nil {
		return HandlerResult{}, err
	}
	wsPeriodSpent, err := protocol.FromPGNumeric(wsPeriodSpentPG)
	if err != nil {
		return HandlerResult{}, err
	}
	var wsMonthlyPtr *protocol.USDAmount
	if wsMonthlyPG.Valid {
		amt, err := protocol.FromPGNumeric(wsMonthlyPG)
		if err != nil {
			return HandlerResult{}, err
		}
		wsMonthlyPtr = &amt
	}

	if err := ValidateSessionBudgetBounds(parentSpent, parentReserved, parentMax, requestedBudget, wsPeriodSpent, wsMonthlyPtr); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeFailedPrecondition, err)
	}

	// Atomically reserve budget on parent session via migration 00008 session_budget_reserve.
	var reserved bool
	var reservedAfter pgtype.Numeric
	var reserveReason string
	if err := hctx.Tx.QueryRow(ctx, `
		SELECT reserved, reserved_budget_usd, reason
		FROM session_budget_reserve($1::uuid, $2::numeric)`,
		parent.ID, requestedBudget.ToPGNumeric(),
	).Scan(&reserved, &reservedAfter, &reserveReason); err != nil {
		return HandlerResult{}, err
	}
	if !reserved {
		return HandlerResult{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session_budget_reserve rejected: %s", reserveReason))
	}

	title := strings.TrimSpace(args.Title)
	if title == "" {
		title = "Child Session"
	}
	if len(title) > 255 {
		title = title[:255]
	}
	title, _ = protocol.DefaultRedactor.RedactText(title)

	childID := newUUIDv7()

	// A child inherits the parent's executing device unless one was requested.
	// When that device is online and has execute access we start the child
	// immediately instead of leaving a task-less session stuck in the queue
	// (ClaimQueuedTaskTx only dispatches task-bound sessions).
	targetDeviceID := deviceID
	if targetDeviceID == nil {
		targetDeviceID = parent.DeviceID
	}
	childStatus := "queued"
	var executionStartedAt, executionDeadlineAt *time.Time
	if targetDeviceID != nil {
		var accessMode, devStatus string
		err := hctx.Tx.QueryRow(ctx, `
			SELECT dw.access_mode, d.status
			FROM devices d
			JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = $2
			WHERE d.id = $1`,
			*targetDeviceID, hctx.WorkspaceID,
		).Scan(&accessMode, &devStatus)
		switch {
		case err == nil:
			if accessMode != "execute" {
				return HandlerResult{}, connect.NewError(connect.CodePermissionDenied, errors.New("device does not have execute access to this workspace"))
			}
			if devStatus == "online" || devStatus == "busy" {
				// NOTE: child sessions created here become active immediately.
				// Capacity is enforced when a queued child is dispatched, not at
				// this insert: this handler runs inside the parent tool
				// transaction, which already holds the parent session lock.
				// Locking the workspace here would invert the canonical
				// workspace -> session -> task order and could deadlock with
				// StartTaskSession. See docs/dev/architecture/task-execution.md.
				childStatus = "active"
				now := time.Now().UTC()
				if hctx.Now != nil {
					now = hctx.Now().UTC()
				}
				deadline := now.Add(5 * time.Minute)
				executionStartedAt = &now
				executionDeadlineAt = &deadline
			}
			deviceID = targetDeviceID
		case errors.Is(err, pgx.ErrNoRows):
			if args.DeviceID != "" {
				return HandlerResult{}, connect.NewError(connect.CodePermissionDenied, errors.New("device not accessible in this workspace"))
			}
		default:
			return HandlerResult{}, err
		}
	}

	row := hctx.Tx.QueryRow(ctx, `
		INSERT INTO sessions (
			id, workspace_id, worktree_id, agent_id, device_id, parent_session_id,
			title, model_override_id, max_budget_usd, status, created_by_user_id,
			session_depth, call_chain, execution_started_at, execution_deadline_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14, $15
		)
		RETURNING
			id, workspace_id, worktree_id, agent_id, device_id, parent_session_id,
			task_id, title, max_budget_usd, spent_usd, reserved_budget_usd,
			status, session_depth, call_chain, created_at, updated_at`,
		childID, hctx.WorkspaceID, worktreeID, agentID, deviceID, parent.ID,
		title, modelOverrideID, requestedBudget.ToPGNumeric(), childStatus, hctx.Scope.UserID,
		nextDepth, nextChain, executionStartedAt, executionDeadlineAt,
	)
	sv, err := scanSessionView(row)
	if err != nil {
		return HandlerResult{}, err
	}

	raw, err := json.Marshal(map[string]any{"session": sv})
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{ResultJSON: raw}, nil
}

type sessionCancelArgs struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason,omitempty"`
}

func handleSessionCancel(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	var args sessionCancelArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	targetID, err := uuid.Parse(strings.TrimSpace(args.SessionID))
	if err != nil || targetID == uuid.Nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("valid session_id is required"))
	}

	target, err := lockSessionForExecutionTx(ctx, hctx.Tx, targetID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HandlerResult{}, connect.NewError(connect.CodeNotFound, errors.New("target session not found"))
		}
		return HandlerResult{}, err
	}
	if target.WorkspaceID != hctx.WorkspaceID {
		return HandlerResult{}, connect.NewError(connect.CodePermissionDenied, errors.New("target session belongs to another workspace"))
	}

	if !CanCancelDescendantSession(hctx.SessionID, target.ID, target.CallChain) {
		return HandlerResult{}, connect.NewError(connect.CodePermissionDenied, errors.New("can only cancel descendant sessions in call_chain"))
	}

	reason := strings.TrimSpace(args.Reason)
	if reason == "" {
		reason = "cancelled_by_ancestor"
	}
	reason, _ = protocol.DefaultRedactor.RedactText(reason)

	var (
		transitioned    bool
		alreadyTerminal bool
		finalStatus     string
		postCommit      func(context.Context)
	)

	if hctx.Board != nil && target.TaskID != nil {
		res, pending, err := hctx.Board.FinishTaskSessionTx(ctx, hctx.Tx, hctx.WorkspaceID, target.ID, "aborted", reason, nil, nil)
		if err != nil {
			return HandlerResult{}, err
		}
		transitioned = res.Transitioned
		alreadyTerminal = !res.Transitioned && isTerminalSessionStatus(res.Status)
		finalStatus = res.Status
		if len(pending) > 0 {
			board := hctx.Board
			wsID := hctx.WorkspaceID
			postCommit = func(pubCtx context.Context) {
				board.PublishEvents(pubCtx, wsID, pending)
			}
		}
	} else {
		var prevStatus string
		var leaseRel, taskRel bool
		var termAt *time.Time
		var outReason string
		if err := hctx.Tx.QueryRow(ctx, `
			SELECT transitioned, previous_status, status, already_terminal, lease_released, task_released, terminal_at, reason
			FROM session_execution_finish($1::uuid, 'aborted', $2::text, NULL::uuid, NULL::bigint)`,
			target.ID, reason,
		).Scan(&transitioned, &prevStatus, &finalStatus, &alreadyTerminal, &leaseRel, &taskRel, &termAt, &outReason); err != nil {
			return HandlerResult{}, err
		}
	}

	if transitioned && target.ParentSessionID != nil && hctx.Board != nil {
		if _, err := hctx.Board.ReleaseChildSessionBudgetTx(ctx, hctx.Tx, hctx.WorkspaceID, target.ID); err != nil {
			return HandlerResult{}, err
		}
	}

	raw, err := json.Marshal(map[string]any{
		"session_id":       target.ID.String(),
		"cancelled":        transitioned,
		"already_terminal": alreadyTerminal,
		"status":           finalStatus,
	})
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{
		ResultJSON: raw,
		PostCommit: postCommit,
	}, nil
}

func scanSessionView(row rowScanner) (sessionView, error) {
	var (
		id, wsID, agentID    uuid.UUID
		wtID, devID, parID   *uuid.UUID
		taskID               *uuid.UUID
		title, status        string
		maxB, spentB, resB   pgtype.Numeric
		depth                int16
		chain                []uuid.UUID
		createdAt, updatedAt time.Time
	)
	if err := row.Scan(
		&id, &wsID, &wtID, &agentID, &devID, &parID,
		&taskID, &title, &maxB, &spentB, &resB,
		&status, &depth, &chain, &createdAt, &updatedAt,
	); err != nil {
		return sessionView{}, err
	}
	maxAmt, err := protocol.FromPGNumeric(maxB)
	if err != nil {
		return sessionView{}, err
	}
	spentAmt, err := protocol.FromPGNumeric(spentB)
	if err != nil {
		return sessionView{}, err
	}
	resAmt, err := protocol.FromPGNumeric(resB)
	if err != nil {
		return sessionView{}, err
	}

	chainStr := make([]string, len(chain))
	for i, c := range chain {
		chainStr[i] = c.String()
	}

	return sessionView{
		ID:                id.String(),
		WorkspaceID:       wsID.String(),
		WorktreeID:        uuidPtrString(wtID),
		AgentID:           agentID.String(),
		DeviceID:          uuidPtrString(devID),
		ParentSessionID:   uuidPtrString(parID),
		TaskID:            uuidPtrString(taskID),
		Title:             title,
		MaxBudgetUSD:      maxAmt.String(),
		SpentUSD:          spentAmt.String(),
		ReservedBudgetUSD: resAmt.String(),
		Status:            status,
		SessionDepth:      depth,
		CallChain:         chainStr,
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
	}, nil
}

func parseOptionalUUID(raw string, field string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	id, err := uuid.Parse(trimmed)
	if err != nil || id == uuid.Nil {
		return nil, fmt.Errorf("invalid %s", field)
	}
	return &id, nil
}

func uuidPtrString(p *uuid.UUID) string {
	if p == nil || *p == uuid.Nil {
		return ""
	}
	return p.String()
}

func decodeSessionOffset(token string) (int, error) {
	if strings.TrimSpace(token) == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errors.New("invalid page_token")
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 0 {
		return 0, errors.New("invalid page_token")
	}
	return n, nil
}
