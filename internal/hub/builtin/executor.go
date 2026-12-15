package builtin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	hubapproval "github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var _ toolv1connect.BuiltinToolServiceHandler = (*Executor)(nil)

const (
	maxIdempotencyKeyLen  = 160
	defaultIdempotencyTTL = 24 * time.Hour
)

var (
	ErrStaleFencingToken     = errors.New("builtin: stale or missing fencing_token")
	ErrIdempotencyConflict   = errors.New("builtin: idempotency_key reused with different request payload")
	ErrIdempotencyInProgress = errors.New("builtin: idempotent request currently in progress")
	ErrPrivilegeEscalation   = errors.New("builtin: privilege escalation forbidden")
)

type scopeCtxKey struct{}

// WithScope attaches a db.Scope to ctx (useful for tests or non-interceptor callers).
func WithScope(ctx context.Context, scope db.Scope) context.Context {
	return context.WithValue(ctx, scopeCtxKey{}, scope)
}

// ScopeFromContext extracts a db.Scope from auth.ScopeFromContext or builtin.WithScope.
func ScopeFromContext(ctx context.Context) (db.Scope, bool) {
	if s, ok := auth.ScopeFromContext(ctx); ok {
		return s, true
	}
	s, ok := ctx.Value(scopeCtxKey{}).(db.Scope)
	return s, ok
}

// ScopeExtractor resolves the authenticated db.Scope from ctx.
type ScopeExtractor func(ctx context.Context) (db.Scope, bool)

// PrincipalExtractor resolves the authenticated auth.Principal from ctx.
type PrincipalExtractor func(ctx context.Context) (auth.Principal, bool)

// TaskChangeTrigger mirrors the board service trigger vocabulary.
const (
	TaskChangeTriggerCreated = "task.created"
	TaskChangeTriggerUpdated = "task.updated"
)

// TaskChangeHook observes a successfully committed task_create/task_update
// builtin. Implementations must be non-blocking (the Hub adapter detaches and
// bounds the work); the interface deliberately does not name tagging so builtin
// stays decoupled from a concrete classification implementation.
type TaskChangeHook interface {
	TaskChanged(ctx context.Context, workspaceID, taskID uuid.UUID, trigger string)
}

// TaskChangeHookFunc adapts a function to TaskChangeHook.
type TaskChangeHookFunc func(ctx context.Context, workspaceID, taskID uuid.UUID, trigger string)

// TaskChanged calls f.
func (f TaskChangeHookFunc) TaskChanged(ctx context.Context, workspaceID, taskID uuid.UUID, trigger string) {
	f(ctx, workspaceID, taskID, trigger)
}

// WithTaskChangeHook installs the post-commit task change observer.
func WithTaskChangeHook(hook TaskChangeHook) ExecutorOption {
	return func(e *Executor) {
		if hook != nil {
			e.taskChangeHook = hook
		}
	}
}

// AgentToolGrant represents an active tool permission granted to an agent in agent_tools.
type AgentToolGrant struct {
	ToolID         uuid.UUID
	BuiltinKey     string
	ToolName       string
	ApprovalPolicy string
	PolicyRules    json.RawMessage
}

// HandlerContext supplies transactional DB access, caller identity, session state,
// and authorized tool grants to a builtin Handler.
type HandlerContext struct {
	Tx                 pgx.Tx
	Pool               *pgxpool.Pool
	Scope              db.Scope
	Principal          auth.Principal
	SessionID          uuid.UUID
	WorkspaceID        uuid.UUID
	AgentID            uuid.UUID
	DeviceID           *uuid.UUID
	SessionDepth       int16
	CallChain          []uuid.UUID
	AllowedTools       map[uuid.UUID]AgentToolGrant
	AllowedBuiltinKeys map[string]AgentToolGrant
	Board              *orchestrator.BoardService
	// TaskChangeHook is invoked by task handlers after their Tx commits.
	TaskChangeHook TaskChangeHook
	Now            func() time.Time
}

// HandlerResult captures the JSON response and optional post-commit hook produced by a Handler.
type HandlerResult struct {
	ResultJSON   json.RawMessage
	AttachmentID string
	PostCommit   func(ctx context.Context)
}

// Handler executes a single hub-side builtin tool inside HandlerContext.Tx.
type Handler interface {
	Execute(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error)
}

// HandlerFunc adapts a function to the Handler interface.
type HandlerFunc func(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error)

// Execute calls f(ctx, hctx, argsJSON).
func (f HandlerFunc) Execute(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	return f(ctx, hctx, argsJSON)
}

// ExecutorOption configures Executor.
type ExecutorOption func(*Executor)

// WithScopeExtractor overrides how db.Scope is extracted from ctx.
func WithScopeExtractor(fn ScopeExtractor) ExecutorOption {
	return func(e *Executor) {
		if fn != nil {
			e.scopeExtractor = fn
		}
	}
}

// WithPrincipalExtractor overrides how auth.Principal is extracted from ctx.
func WithPrincipalExtractor(fn PrincipalExtractor) ExecutorOption {
	return func(e *Executor) {
		if fn != nil {
			e.principalExtractor = fn
		}
	}
}

// WithClock overrides time.Now on Executor.
func WithClock(now func() time.Time) ExecutorOption {
	return func(e *Executor) {
		if now != nil {
			e.now = now
		}
	}
}

// WithSkipDefaultHandlers skips registering built-in task/agent/session handlers (mostly for isolated unit tests).
func WithSkipDefaultHandlers() ExecutorOption {
	return func(e *Executor) {
		e.skipDefaults = true
	}
}

// Executor implements toolv1connect.BuiltinToolServiceHandler, enforces hub_idempotency_keys
// and session fencing tokens, and provides RegisterHandler for extensible Wave 6 memory tools.
type Executor struct {
	pool               *pgxpool.Pool
	board              *orchestrator.BoardService
	scopeExtractor     ScopeExtractor
	principalExtractor PrincipalExtractor
	taskChangeHook     TaskChangeHook
	now                func() time.Time
	skipDefaults       bool

	mu       sync.RWMutex
	handlers map[string]Handler
}

// NewExecutor constructs an Executor and registers the canonical task, agent, and session handlers.
func NewExecutor(pool *pgxpool.Pool, board *orchestrator.BoardService, opts ...ExecutorOption) (*Executor, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	e := &Executor{
		pool:               pool,
		board:              board,
		scopeExtractor:     ScopeFromContext,
		principalExtractor: auth.PrincipalFromContext,
		now:                time.Now,
		handlers:           make(map[string]Handler),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if !e.skipDefaults {
		e.registerTaskHandlers()
		e.registerAgentHandlers()
		e.registerSessionHandlers()
	}
	return e, nil
}

// RegisterHandler registers (or replaces) the Handler for builtinKey in a thread-safe manner.
// Wave 6 (#23) uses this to attach memory_search and memory_write during consolidation.
func (e *Executor) RegisterHandler(builtinKey string, h Handler) {
	key := strings.TrimSpace(builtinKey)
	if key == "" || h == nil {
		return
	}
	e.mu.Lock()
	e.handlers[key] = h
	e.mu.Unlock()
}

// RegisterHandlerFunc is a convenience wrapper around RegisterHandler for HandlerFunc.
func (e *Executor) RegisterHandlerFunc(builtinKey string, fn HandlerFunc) {
	if fn == nil {
		return
	}
	e.RegisterHandler(builtinKey, fn)
}

// GetHandler looks up a registered Handler for builtinKey.
func (e *Executor) GetHandler(builtinKey string) (Handler, bool) {
	e.mu.RLock()
	h, ok := e.handlers[strings.TrimSpace(builtinKey)]
	e.mu.RUnlock()
	return h, ok
}

// ValidateSessionFencingToken verifies that the caller's fencing_token matches the session's
// active execution_fencing_token epoch.
func ValidateSessionFencingToken(expected *int64, provided int64) error {
	if expected != nil {
		if provided <= 0 || provided != *expected {
			return fmt.Errorf("%w: expected %d, got %d", ErrStaleFencingToken, *expected, provided)
		}
		return nil
	}
	if provided > 0 {
		return fmt.Errorf("%w: session has no active fencing token, got %d", ErrStaleFencingToken, provided)
	}
	return nil
}

// ComputeBuiltinRequestHash produces a deterministic SHA-256 digest over session_id,
// builtin_key, and canonicalized arguments_json for hub_idempotency_keys verification.
func ComputeBuiltinRequestHash(sessionID uuid.UUID, builtinKey string, argsJSON []byte) (string, error) {
	canonical, err := canonicalizeJSON(argsJSON)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(sessionID.String()))
	h.Write([]byte{0})
	h.Write([]byte(builtinKey))
	h.Write([]byte{0})
	h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeBuiltinRequestHashForCaller extends the request fingerprint with the
// authenticated caller identity and persisted message block. Cached responses
// therefore cannot be replayed by a different device/user or for a different
// block even within the same workspace.
func ComputeBuiltinRequestHashForCaller(sessionID uuid.UUID, builtinKey string, argsJSON []byte, callerKey, messageBlockID string) (string, error) {
	canonical, err := canonicalizeJSON(argsJSON)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, part := range []string{
		sessionID.String(), builtinKey, string(canonical), callerKey, messageBlockID,
	} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func builtinCallerKey(scope db.Scope) string {
	if scope.DeviceID != nil && *scope.DeviceID != uuid.Nil {
		return "device:" + scope.DeviceID.String()
	}
	if scope.UserID != nil && *scope.UserID != uuid.Nil {
		return "user:" + scope.UserID.String()
	}
	return "anonymous"
}

// ExecuteBuiltin validates authentication, session fencing_token, agent tool authorization,
// and hub_idempotency_keys before executing the registered Handler inside a fail-closed RLS tx.
func (e *Executor) ExecuteBuiltin(
	ctx context.Context,
	req *connect.Request[toolv1.ExecuteBuiltinRequest],
) (*connect.Response[toolv1.ExecuteBuiltinResponse], error) {
	scope, ok := e.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated principal required"))
	}
	if scope.WorkspaceID == nil || *scope.WorkspaceID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, db.ErrMissingWorkspaceID)
	}
	workspaceID := *scope.WorkspaceID

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid session_id is required"))
	}

	builtinKey := strings.TrimSpace(req.Msg.GetBuiltinKey())
	if builtinKey == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("builtin_key is required"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", maxIdempotencyKeyLen))
	}

	var msgBlockID *uuid.UUID
	if rawBlock := strings.TrimSpace(req.Msg.GetMessageBlockId()); rawBlock != "" {
		parsed, err := uuid.Parse(rawBlock)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid message_block_id"))
		}
		msgBlockID = &parsed
	}

	rawArgs := strings.TrimSpace(req.Msg.GetArgumentsJson())
	if rawArgs == "" {
		rawArgs = "{}"
	}
	if !json.Valid([]byte(rawArgs)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("arguments_json must be valid JSON"))
	}
	redactedArgs, _ := protocol.DefaultRedactor.RedactJSON([]byte(rawArgs))
	if !json.Valid(redactedArgs) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("arguments_json invalid after redaction"))
	}

	blockIDKey := ""
	if msgBlockID != nil {
		blockIDKey = msgBlockID.String()
	}
	reqHash, err := ComputeBuiltinRequestHashForCaller(sessionID, builtinKey, redactedArgs, builtinCallerKey(scope), blockIDKey)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	handler, ok := e.GetHandler(builtinKey)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("builtin tool %q has no registered handler", builtinKey))
	}

	principal, _ := e.principalExtractor(ctx)

	var resp *toolv1.ExecuteBuiltinResponse
	var postCommit func(context.Context)

	txErr := db.WithScopeTx(ctx, e.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		sess, err := lockSessionForExecutionTx(ctx, tx, sessionID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found in workspace"))
			}
			return err
		}
		if sess.WorkspaceID != workspaceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("session workspace mismatch"))
		}
		if isTerminalSessionStatus(sess.Status) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session is terminal (%s)", sess.Status))
		}
		if scope.DeviceID != nil && sess.DeviceID != nil && *sess.DeviceID != *scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("session is bound to another device"))
		}
		if msgBlockID != nil {
			var exists bool
			if err := tx.QueryRow(ctx, `
				SELECT exists(
					SELECT 1 FROM message_blocks
					WHERE id = $1 AND session_id = $2 AND workspace_id = $3
				)`, *msgBlockID, sess.ID, sess.WorkspaceID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return connect.NewError(connect.CodePermissionDenied, errors.New("message_block_id does not belong to this session"))
			}
		}

		if err := ValidateSessionFencingToken(sess.ExecutionFencingToken, req.Msg.GetFencingToken()); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, err)
		}

		allowedTools, allowedKeys, err := loadAgentToolsTx(ctx, tx, sess.AgentID)
		if err != nil {
			return err
		}

		// Verify tool catalog entry, agent_tools authorization and approval
		// BEFORE consulting the idempotency cache so cached responses cannot
		// bypass current session/device/fencing/authorization checks.
		approvalID, err := validateBuiltinToolAuthorizationTx(ctx, tx, sess, scope, builtinKey, redactedArgs, msgBlockID, allowedTools)
		if err != nil {
			return err
		}

		if idemKey != "" {
			cached, hit, err := e.acquireIdempotencyTx(ctx, tx, workspaceID, idemKey, "builtin:"+builtinKey, reqHash)
			if err != nil {
				return err
			}
			if hit {
				cached.Deduplicated = true
				resp = cached
				return nil
			}
		}
		if approvalID != nil {
			if err := consumeApprovalTx(ctx, tx, workspaceID, sess.ID, *approvalID, builtinKey, redactedArgs); err != nil {
				return err
			}
		}

		hctx := HandlerContext{
			Tx:                 tx,
			Pool:               e.pool,
			Scope:              scope,
			Principal:          principal,
			SessionID:          sess.ID,
			WorkspaceID:        sess.WorkspaceID,
			AgentID:            sess.AgentID,
			DeviceID:           sess.DeviceID,
			SessionDepth:       sess.SessionDepth,
			CallChain:          sess.CallChain,
			AllowedTools:       allowedTools,
			AllowedBuiltinKeys: allowedKeys,
			Board:              e.board,
			TaskChangeHook:     e.taskChangeHook,
			Now:                e.now,
		}

		res, err := handler.Execute(ctx, hctx, redactedArgs)
		if err != nil {
			return err
		}

		outJSON := res.ResultJSON
		if len(bytes.TrimSpace(outJSON)) == 0 {
			outJSON = json.RawMessage(`{}`)
		} else {
			outJSON, _ = protocol.DefaultRedactor.RedactJSON(outJSON)
			if !json.Valid(outJSON) {
				outJSON = json.RawMessage(`{}`)
			}
		}

		resp = &toolv1.ExecuteBuiltinResponse{
			Success:      true,
			ResultJson:   string(outJSON),
			Deduplicated: false,
			AttachmentId: res.AttachmentID,
		}
		postCommit = res.PostCommit

		if idemKey != "" {
			if err := e.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
				return err
			}
		}
		return nil
	})
	if txErr != nil {
		return nil, mapBuiltinError(txErr)
	}

	if postCommit != nil {
		postCommit(ctx)
	}
	return connect.NewResponse(resp), nil
}

type sessionExecRow struct {
	ID                    uuid.UUID
	WorkspaceID           uuid.UUID
	WorktreeID            *uuid.UUID
	AgentID               uuid.UUID
	DeviceID              *uuid.UUID
	ParentSessionID       *uuid.UUID
	TaskID                *uuid.UUID
	MaxBudgetUSD          pgtype.Numeric
	SpentUSD              pgtype.Numeric
	ReservedBudgetUSD     pgtype.Numeric
	Status                string
	SessionDepth          int16
	CallChain             []uuid.UUID
	ExecutionFencingToken *int64
	HeadMessageID         *uuid.UUID
}

func lockSessionForExecutionTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) (sessionExecRow, error) {
	var s sessionExecRow
	err := tx.QueryRow(ctx, `
		SELECT
			id, workspace_id, worktree_id, agent_id, device_id,
			parent_session_id, task_id, max_budget_usd, spent_usd,
			reserved_budget_usd, status, session_depth, call_chain,
			execution_fencing_token, head_message_id
		FROM sessions
		WHERE id = $1
		FOR UPDATE`,
		sessionID,
	).Scan(
		&s.ID, &s.WorkspaceID, &s.WorktreeID, &s.AgentID, &s.DeviceID,
		&s.ParentSessionID, &s.TaskID, &s.MaxBudgetUSD, &s.SpentUSD,
		&s.ReservedBudgetUSD, &s.Status, &s.SessionDepth, &s.CallChain,
		&s.ExecutionFencingToken, &s.HeadMessageID,
	)
	return s, err
}

func loadAgentToolsTx(ctx context.Context, tx pgx.Tx, agentID uuid.UUID) (map[uuid.UUID]AgentToolGrant, map[string]AgentToolGrant, error) {
	rows, err := tx.Query(ctx, `
		SELECT at.tool_id, COALESCE(t.builtin_key, ''), t.name, at.approval_policy, at.policy_rules
		FROM agent_tools at
		JOIN tools t ON t.id = at.tool_id
		WHERE at.agent_id = $1 AND t.is_enabled = true
		ORDER BY at.tool_id ASC`,
		agentID,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	byID := make(map[uuid.UUID]AgentToolGrant)
	byKey := make(map[string]AgentToolGrant)
	for rows.Next() {
		var g AgentToolGrant
		if err := rows.Scan(&g.ToolID, &g.BuiltinKey, &g.ToolName, &g.ApprovalPolicy, &g.PolicyRules); err != nil {
			return nil, nil, err
		}
		if g.ApprovalPolicy == "deny" {
			continue
		}
		byID[g.ToolID] = g
		if g.BuiltinKey != "" {
			byKey[g.BuiltinKey] = g
		}
	}
	return byID, byKey, rows.Err()
}

// validateBuiltinToolAuthorizationTx verifies catalog membership, agent_tools
// grant, execution target, and (for require_approval) the exact approved
// arguments/status. It does not consume the approval marker so cached
// idempotency replays can still be authorized without double-consuming.
func validateBuiltinToolAuthorizationTx(
	ctx context.Context,
	tx pgx.Tx,
	sess sessionExecRow,
	scope db.Scope,
	builtinKey string,
	argsJSON []byte,
	msgBlockID *uuid.UUID,
	allowedTools map[uuid.UUID]AgentToolGrant,
) (*uuid.UUID, error) {
	agentID := sess.AgentID
	var (
		toolID     uuid.UUID
		execTarget string
		isEnabled  bool
	)
	err := tx.QueryRow(ctx, `
		SELECT id, execution_target, is_enabled
		FROM tools
		WHERE builtin_key = $1
		LIMIT 1`,
		builtinKey,
	).Scan(&toolID, &execTarget, &isEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		// Fail closed: every builtin handler must have a global catalog row
		// (builtin.SyncGlobalCatalog) so agent_tools grants and approval
		// policies are always enforced.
		return nil, connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("builtin tool %q is not in the global tool catalog", builtinKey))
	}
	if err != nil {
		return nil, err
	}
	if !isEnabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("builtin tool %q is disabled", builtinKey))
	}
	if execTarget != "hub" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("builtin tool %q has execution_target=%q, expected hub", builtinKey, execTarget))
	}

	grant, ok := allowedTools[toolID]
	if !ok {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("builtin tool %q is not granted to agent %s", builtinKey, agentID))
	}
	if grant.ApprovalPolicy == "require_approval" {
		if msgBlockID == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("builtin tool %q requires approval and message_block_id", builtinKey))
		}
		approvalID, err := validateApprovalTx(ctx, tx, sess, scope, builtinKey, argsJSON, *msgBlockID)
		if err != nil {
			return nil, err
		}
		return &approvalID, nil
	}
	return nil, nil
}

// validateApprovalTx verifies an approval matches the exact tool and redacted
// arguments being executed (including human-modified arguments), shares the
// executable-approval checkpoint/tree/epoch binding checks with the Hub
// execution-claim validator, and requires a durable claimed/completed Hub
// execution claim for approval-gated execution. The claim requirement applies
// to device-driven execution and also prevents legacy/unbound approvals from
// being executed directly. Cached idempotency replays validate without
// consuming the approval marker twice.
func validateApprovalTx(
	ctx context.Context,
	tx pgx.Tx,
	sess sessionExecRow,
	scope db.Scope,
	builtinKey string,
	argsJSON []byte,
	msgBlockID uuid.UUID,
) (uuid.UUID, error) {
	var (
		approvalID      uuid.UUID
		blockID         uuid.UUID
		toolName        string
		status          string
		expiresAt       time.Time
		snapshot        []byte
		modified        []byte
		checkpointID    *uuid.UUID
		expectedTreeSHA *string
		expectedFencing *int64
	)
	workspaceID := sess.WorkspaceID
	sessionID := sess.ID
	err := tx.QueryRow(ctx, `
		SELECT id, message_block_id, tool_name, status, expires_at,
		       arguments_snapshot, COALESCE(modified_arguments, 'null'::jsonb),
		       checkpoint_id, expected_git_tree_sha, expected_fencing_token
		FROM tool_approvals
		WHERE workspace_id = $1 AND session_id = $2 AND message_block_id = $3
		  AND expires_at > now()
		FOR UPDATE`,
		workspaceID, sessionID, msgBlockID,
	).Scan(&approvalID, &blockID, &toolName, &status, &expiresAt, &snapshot, &modified,
		&checkpointID, &expectedTreeSHA, &expectedFencing)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("builtin tool %q lacks an unexpired tool_approvals record", builtinKey))
	}
	if err != nil {
		return uuid.Nil, err
	}
	if blockID != msgBlockID {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("approval %s block binding mismatch", approvalID))
	}
	// Direct builtin authorization must enforce the same persisted block/head
	// binding as device execution claims: the approval block must be a
	// tool_use block on the current assistant session head, and the durable
	// claim's tool_call_id must match that persisted block.
	var (
		blockMessageID   uuid.UUID
		blockType        string
		blockToolCallID  *string
		blockSessionID   uuid.UUID
		blockWorkspaceID uuid.UUID
		messageRole      string
		messageSessionID uuid.UUID
	)
	if err := tx.QueryRow(ctx, `
		SELECT mb.message_id, mb.block_type, mb.tool_call_id, mb.session_id, mb.workspace_id,
		       m.role, m.session_id
		FROM message_blocks mb
		JOIN messages m ON m.id = mb.message_id AND m.session_id = mb.session_id
		WHERE mb.id = $1 AND mb.session_id = $2 AND mb.workspace_id = $3`,
		msgBlockID, sessionID, workspaceID,
	).Scan(&blockMessageID, &blockType, &blockToolCallID, &blockSessionID, &blockWorkspaceID,
		&messageRole, &messageSessionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("approval %s message block is missing or outside the session scope", approvalID))
		}
		return uuid.Nil, err
	}
	if blockSessionID != sessionID || blockWorkspaceID != workspaceID || messageSessionID != sessionID {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval message block scope binding mismatch"))
	}
	if blockType != "tool_use" || blockToolCallID == nil || strings.TrimSpace(*blockToolCallID) == "" {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval block is not a persisted tool_use"))
	}
	if sess.HeadMessageID == nil || *sess.HeadMessageID != blockMessageID {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("stale_branch_head: approval block does not belong to the current session head"))
	}
	if messageRole != "assistant" {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("approval block message role %q is not assistant", messageRole))
	}
	if status != "approved" && status != "modified_approved" {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("builtin tool %q approval status is %q", builtinKey, status))
	}
	if toolName != builtinKey {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("approval %s is for tool %q, not %q", approvalID, toolName, builtinKey))
	}
	if !expiresAt.After(time.Now().UTC()) {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("approval %s has expired", approvalID))
	}
	if sess.ExecutionFencingToken == nil || *sess.ExecutionFencingToken <= 0 {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval execution requires a live session fencing epoch"))
	}
	if err := hubapproval.ValidateApprovalExecutionBindings(checkpointID, expectedTreeSHA, expectedFencing, *sess.ExecutionFencingToken); err != nil {
		return uuid.Nil, err
	}
	// Verify the checkpoint row is the session's and pins the expected tree.
	var (
		cpSessionID uuid.UUID
		cpTreeSHA   *string
	)
	if err := tx.QueryRow(ctx, `
		SELECT session_id, git_tree_sha
		FROM checkpoints
		WHERE id = $1 AND workspace_id = $2`,
		*checkpointID, workspaceID,
	).Scan(&cpSessionID, &cpTreeSHA); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("approval checkpoint not found"))
		}
		return uuid.Nil, err
	}
	if cpSessionID != sessionID || cpTreeSHA == nil || strings.TrimSpace(*cpTreeSHA) == "" || strings.TrimSpace(*cpTreeSHA) != strings.TrimSpace(*expectedTreeSHA) {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval checkpoint/tree binding does not match this session"))
	}
	if sess.WorktreeID != nil {
		var (
			worktreeFence int64
			leaseSession  *uuid.UUID
			leaseDevice   *uuid.UUID
			leaseLive     bool
			worktreeState string
		)
		if err := tx.QueryRow(ctx, `
			SELECT fencing_token, status, lease_session_id, lease_device_id,
			       (lease_expires_at IS NOT NULL AND lease_expires_at > clock_timestamp())
			FROM worktrees
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			*sess.WorktreeID, workspaceID,
		).Scan(&worktreeFence, &worktreeState, &leaseSession, &leaseDevice, &leaseLive); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("session worktree not found"))
			}
			return uuid.Nil, err
		}
		if worktreeFence != *sess.ExecutionFencingToken {
			return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("stale_fencing_token: worktree epoch advanced"))
		}
		if worktreeState != "active" || leaseSession == nil || *leaseSession != sessionID || !leaseLive {
			return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("worktree lease is not active for this session"))
		}
		if leaseDevice == nil || sess.DeviceID == nil || *leaseDevice != *sess.DeviceID {
			return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("worktree lease is held by another device"))
		}
	}
	effectiveArgs, effErr := hubapproval.EffectiveApprovedArguments(status, snapshot, modified)
	if effErr != nil {
		return uuid.Nil, effErr
	}
	if !jsonArgumentsEqual(effectiveArgs, argsJSON) {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("arguments do not match approval %s", approvalID))
	}
	fingerprint, fpErr := protocol.RedactedJSONFingerprint(effectiveArgs)
	if fpErr != nil {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("approved arguments invalid: %w", fpErr))
	}
	var (
		claimDevice   uuid.UUID
		claimBlock    uuid.UUID
		claimToolCall string
		claimToolName string
		claimFP       string
		claimStatus   string
	)
	if err := tx.QueryRow(ctx, `
		SELECT device_id, message_block_id, tool_call_id, tool_name, arguments_fingerprint, status
		FROM approval_execution_claims
		WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3
		FOR UPDATE`,
		approvalID, workspaceID, sessionID,
	).Scan(&claimDevice, &claimBlock, &claimToolCall, &claimToolName, &claimFP, &claimStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("approval_execution_legacy_cutover: approval has no Hub execution claim; refusing to execute without claim-protocol authority"))
		}
		return uuid.Nil, err
	}
	if claimStatus != "claimed" && claimStatus != "completed" {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("approval execution claim status %q is not executable; the executing node must claim it first", claimStatus))
	}
	if claimBlock != msgBlockID || claimToolName != builtinKey || claimFP != fingerprint ||
		claimToolCall != strings.TrimSpace(*blockToolCallID) {
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval execution claim identity does not match the approval/block/tool/arguments"))
	}
	if scope.DeviceID != nil && claimDevice != *scope.DeviceID {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied,
			errors.New("approval execution claim belongs to another device"))
	}
	if sess.DeviceID != nil && claimDevice != *sess.DeviceID {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied,
			errors.New("approval execution claim belongs to another device than the session"))
	}
	return approvalID, nil
}

// consumeApprovalTx records a single-use consumption marker for an already
// validated approval in the same transaction as execution.
func consumeApprovalTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	sessionID uuid.UUID,
	approvalID uuid.UUID,
	builtinKey string,
	argsJSON []byte,
) error {
	requestHash, err := ComputeBuiltinRequestHash(sessionID, builtinKey, argsJSON)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (
			workspace_id, idempotency_key, operation, request_hash, status, response_payload, expires_at
		) VALUES ($1, $2, 'builtin_approval_consume', $3, 'completed', '{}'::jsonb, $4)
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		workspaceID, approvalConsumptionKey(approvalID), requestHash, time.Now().UTC().Add(7*24*time.Hour),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("approval %s has already been consumed", approvalID))
	}
	return nil
}

func approvalConsumptionKey(approvalID uuid.UUID) string {
	return "builtin_approval:" + approvalID.String()
}

func jsonArgumentsEqual(a, b []byte) bool {
	ca, err := canonicalizeJSON(a)
	if err != nil {
		return false
	}
	cb, err := canonicalizeJSON(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

func (e *Executor) acquireIdempotencyTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key string,
	operation string,
	reqHash string,
) (*toolv1.ExecuteBuiltinResponse, bool, error) {
	expiresAt := e.now().UTC().Add(defaultIdempotencyTTL)
	tag, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (
			workspace_id, idempotency_key, operation, request_hash, status, expires_at
		) VALUES ($1, $2, $3, $4, 'in_progress', $5)
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		workspaceID, key, operation, reqHash, expiresAt,
	)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() > 0 {
		return nil, false, nil
	}

	var existingOp, existingHash, status string
	var payload []byte
	var existingExp time.Time
	if err := tx.QueryRow(ctx, `
		SELECT operation, request_hash, status, response_payload, expires_at
		FROM hub_idempotency_keys
		WHERE workspace_id = $1 AND idempotency_key = $2
		FOR UPDATE`,
		workspaceID, key,
	).Scan(&existingOp, &existingHash, &status, &payload, &existingExp); err != nil {
		return nil, false, err
	}

	if !existingExp.After(e.now().UTC()) {
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET operation = $3, request_hash = $4, status = 'in_progress', response_payload = NULL, expires_at = $5
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			workspaceID, key, operation, reqHash, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	if existingOp != operation || existingHash != reqHash {
		return nil, false, connect.NewError(connect.CodeAlreadyExists, ErrIdempotencyConflict)
	}
	switch status {
	case "completed":
		out := &toolv1.ExecuteBuiltinResponse{}
		if len(payload) > 0 {
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, out); err != nil {
				return nil, false, fmt.Errorf("unmarshal cached builtin response: %w", err)
			}
		}
		return out, true, nil
	case "in_progress":
		return nil, false, connect.NewError(connect.CodeAborted, ErrIdempotencyInProgress)
	default:
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET status = 'in_progress', response_payload = NULL, expires_at = $3
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			workspaceID, key, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
}

func (e *Executor) completeIdempotencyTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key string,
	resp *toolv1.ExecuteBuiltinResponse,
) error {
	raw, err := protojson.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal builtin idempotency payload: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE hub_idempotency_keys
		SET status = 'completed', response_payload = $3
		WHERE workspace_id = $1 AND idempotency_key = $2`,
		workspaceID, key, raw,
	)
	return err
}

func canonicalizeJSON(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("invalid arguments_json: %w", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func isTerminalSessionStatus(status string) bool {
	switch status {
	case "completed", "failed", "aborted", "archived":
		return true
	default:
		return false
	}
}

func mapBuiltinError(err error) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	if errors.Is(err, db.ErrMissingPrincipal) || errors.Is(err, db.ErrMissingWorkspaceID) {
		return connect.NewError(connect.CodeUnauthenticated, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy"))
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, errors.New(pgErr.Message))
		case "23503", "23514":
			return connect.NewError(connect.CodeInvalidArgument, errors.New(pgErr.Message))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}

func newUUIDv7() uuid.UUID {
	if id, err := uuid.NewV7(); err == nil {
		return id
	}
	return uuid.New()
}
