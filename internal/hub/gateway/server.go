package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultLeaseSeconds            int32 = 60
	defaultExecutionTimeoutSeconds int32 = 300
	maxIdempotencyKeyLen                 = 160
	gatewayIdempotencyTTL                = 24 * time.Hour
)

// ChatStreamer handles bidirectional StreamChat RPCs.
// Wave 3 #13 (llmgw) implements this interface and is wired during consolidation.
type ChatStreamer interface {
	StreamChat(ctx context.Context, stream *connect.BidiStream[hubv1.StreamChatRequest, hubv1.StreamChatResponse]) error
}

// SessionFinalizer runs the task-aware terminal transition (session finish plus
// board automation) inside the caller's transaction. orchestrator.BoardService
// implements it; a nil finalizer falls back to the raw session_execution_finish
// SQL path.
type SessionFinalizer interface {
	FinishTaskSessionTx(ctx context.Context, tx pgx.Tx, workspaceID, sessionID uuid.UUID, terminalStatus, terminalReason string, actorDeviceID *uuid.UUID, expectedFencingToken *int64) (orchestrator.SessionFinishResult, []orchestrator.PendingBoardEvent, error)
	PublishEvents(ctx context.Context, workspaceID uuid.UUID, events []orchestrator.PendingBoardEvent)
}

// HTTPScopeAuthenticator extracts a fail-closed db.Scope from an HTTP request (e.g. for SSE endpoints).
type HTTPScopeAuthenticator func(r *http.Request) (db.Scope, error)

// ServerConfig configures the Gateway ConnectRPC and SSE server.
type ServerConfig struct {
	Pool               *pgxpool.Pool
	Broker             *Broker
	Flusher            *Flusher
	ChatStreamer       ChatStreamer
	Board              SessionFinalizer
	ScopeExtractor     func(ctx context.Context) (db.Scope, bool)
	PrincipalExtractor func(ctx context.Context) (auth.Principal, bool)
	HTTPAuthenticator  HTTPScopeAuthenticator
	HeartbeatInterval  time.Duration
	Now                func() time.Time
	Logger             *slog.Logger
	Tracer             trace.Tracer

	// OnSessionCompleted is an optional post-commit hook fired after a session
	// successfully transitions to a terminal state. It must be non-blocking:
	// implementations are expected to hand off work asynchronously, and any
	// failure there must never fail SessionFinish.
	OnSessionCompleted func(ctx context.Context, sessionID uuid.UUID)
}

// Server implements hubv1connect.HubControlServiceHandler and hubv1connect.CheckpointServiceHandler,
// plus HTTP SSE stream handlers.
type Server struct {
	pool               *pgxpool.Pool
	broker             *Broker
	flusher            *Flusher
	chatStreamer       ChatStreamer
	board              SessionFinalizer
	scopeExtractor     func(ctx context.Context) (db.Scope, bool)
	principalExtractor func(ctx context.Context) (auth.Principal, bool)
	httpAuth           HTTPScopeAuthenticator
	heartbeatInterval  time.Duration
	now                func() time.Time
	logger             *slog.Logger
	tracer             trace.Tracer
	onSessionCompleted func(ctx context.Context, sessionID uuid.UUID)
}

var (
	_ hubv1connect.HubControlServiceHandler = (*Server)(nil)
	_ hubv1connect.CheckpointServiceHandler = (*Server)(nil)
)

// NewServer constructs a gateway Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Pool == nil {
		return nil, db.ErrNilPool
	}
	broker := cfg.Broker
	if broker == nil {
		broker = NewBroker(BrokerConfig{Now: cfg.Now})
	}
	flusher := cfg.Flusher
	if flusher == nil {
		var err error
		flusher, err = NewFlusher(FlusherConfig{
			Pool:   cfg.Pool,
			Clock:  cfg.Now,
			Logger: cfg.Logger,
		})
		if err != nil {
			return nil, err
		}
	}
	scopeEx := cfg.ScopeExtractor
	if scopeEx == nil {
		scopeEx = auth.ScopeFromContext
	}
	principalEx := cfg.PrincipalExtractor
	if principalEx == nil {
		principalEx = auth.PrincipalFromContext
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	hbInterval := cfg.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = defaultSSEHeartbeatInterval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	tracer := cfg.Tracer
	if tracer == nil {
		tracer = otel.Tracer("github.com/devcxl/agent-mesh/internal/hub/gateway")
	}

	return &Server{
		pool:               cfg.Pool,
		broker:             broker,
		flusher:            flusher,
		chatStreamer:       cfg.ChatStreamer,
		board:              cfg.Board,
		scopeExtractor:     scopeEx,
		principalExtractor: principalEx,
		httpAuth:           cfg.HTTPAuthenticator,
		heartbeatInterval:  hbInterval,
		now:                nowFn,
		logger:             logger,
		tracer:             tracer,
		onSessionCompleted: cfg.OnSessionCompleted,
	}, nil
}

// Broker returns the server's PubSub broker.
func (s *Server) Broker() *Broker { return s.broker }

// Flusher returns the server's block Flusher.
func (s *Server) Flusher() *Flusher { return s.flusher }

// AcquireWorktreeLease acquires an exclusive fenced lease on a worktree for a session.
func (s *Server) AcquireWorktreeLease(
	ctx context.Context,
	req *connect.Request[hubv1.AcquireWorktreeLeaseRequest],
) (*connect.Response[hubv1.AcquireWorktreeLeaseResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device actor required to acquire worktree lease"))
	}

	worktreeID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetWorktreeId()))
	if err != nil || worktreeID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid worktree_id"))
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	leaseSeconds := req.Msg.GetLeaseSeconds()
	if leaseSeconds == 0 {
		leaseSeconds = defaultLeaseSeconds
	}
	if leaseSeconds < 1 || leaseSeconds > 3600 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("lease_seconds must be between 1 and 3600"))
	}
	timeoutSeconds := req.Msg.GetExecutionTimeoutSeconds()
	if timeoutSeconds == 0 {
		timeoutSeconds = defaultExecutionTimeoutSeconds
	}
	if timeoutSeconds < 30 || timeoutSeconds > 86400 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("execution_timeout_seconds must be between 30 and 86400"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}
	leaseOwnerID := strings.TrimSpace(req.Msg.GetLeaseOwnerId())
	if len(leaseOwnerID) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("lease_owner_id exceeds 128 characters"))
	}

	var expectedTok *int64
	if req.Msg.ExpectedFencingToken != nil {
		v := req.Msg.GetExpectedFencingToken()
		expectedTok = &v
	}

	reqHash := hashStrings("AcquireWorktreeLease", worktreeID.String(), sessionID.String(), scope.DeviceID.String(), fmt.Sprintf("%v", expectedTok), fmt.Sprintf("%d:%d:%s", leaseSeconds, timeoutSeconds, leaseOwnerID))

	var resp *hubv1.AcquireWorktreeLeaseResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.AcquireWorktreeLease", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.AcquireWorktreeLeaseResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		// Mixed-version cutover guard: a session that has claim-protocol
		// approval rows must only be acquired by a node that advertises the
		// claim protocol. Old nodes send version 0 and could otherwise resume
		// and execute a claim-protocol approval without ever updating its
		// claim, allowing a later new-node replay.
		if req.Msg.GetExecutionClaimProtocolVersion() < 1 {
			var sessionUsesClaims bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM approval_execution_claims
					WHERE session_id = $1 AND workspace_id = $2
				)`, sessionID, *scope.WorkspaceID,
			).Scan(&sessionUsesClaims); err != nil {
				return err
			}
			if sessionUsesClaims {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("approval_claim_protocol_required: this session has claim-protocol approvals and requires a claim-capable node"))
			}
		}

		// A waiting_input session with a pending turn (or a queued row that a
		// node starts directly) becomes active here. It must pass the same
		// workspace/device capacity gate as a fresh start; otherwise two idle
		// sessions could promote themselves past max_concurrent_sessions.
		var (
			sessionStatus string
			sessionToken  *int64
		)
		statusErr := tx.QueryRow(ctx, `
			SELECT status, execution_fencing_token FROM sessions WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		).Scan(&sessionStatus, &sessionToken)
		if statusErr != nil && !errors.Is(statusErr, pgx.ErrNoRows) {
			return statusErr
		}
		if statusErr == nil && (sessionStatus == "waiting_input" || sessionStatus == "queued" ||
			(sessionStatus == "active" && sessionToken == nil)) {
			var (
				admitted bool
				reason   string
			)
			if err := tx.QueryRow(ctx, `
				SELECT admitted, reason
				FROM session_start_admit($1::uuid, $2::uuid, $3::uuid)`,
				*scope.WorkspaceID, sessionID, *scope.DeviceID,
			).Scan(&admitted, &reason); err != nil {
				return err
			}
			if !admitted {
				resp = &hubv1.AcquireWorktreeLeaseResponse{Acquired: false, Reason: reason}
				if idemKey != "" {
					payload, err := protojson.Marshal(resp)
					if err != nil {
						return err
					}
					if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
						return err
					}
				}
				return nil
			}
		}

		var (
			acquired bool
			token    *int64
			expires  *time.Time
			deadline *time.Time
			reason   string
		)
		const q = `
			SELECT acquired, fencing_token, lease_expires_at, execution_deadline_at, reason
			FROM worktree_lease_acquire($1, $2, $3, $4, $5, $6)`
		if err := tx.QueryRow(ctx, q, worktreeID, sessionID, *scope.DeviceID, expectedTok, leaseSeconds, timeoutSeconds).Scan(
			&acquired, &token, &expires, &deadline, &reason,
		); err != nil {
			return err
		}

		if reason == "session_not_found" || reason == "worktree_not_found" {
			return connect.NewError(connect.CodeNotFound, errors.New(reason))
		}

		if acquired {
			if _, err := tx.Exec(ctx, `
				UPDATE worktrees
				SET lease_owner_id = COALESCE(NULLIF($2, ''), lease_owner_id),
				    last_heartbeat_at = now()
				WHERE id = $1 AND lease_session_id = $3`,
				worktreeID, leaseOwnerID, sessionID,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE sessions
				SET lease_owner_id = COALESCE(NULLIF($2, ''), lease_owner_id),
				    last_heartbeat_at = now(),
				    status = CASE WHEN status = 'queued' THEN 'active' ELSE status END
				WHERE id = $1`,
				sessionID, leaseOwnerID,
			); err != nil {
				return err
			}
		}

		out := &hubv1.AcquireWorktreeLeaseResponse{
			Acquired: acquired,
			Reason:   reason,
		}
		if token != nil {
			out.FencingToken = *token
		}
		if expires != nil {
			out.LeaseExpiresAt = timestamppb.New(*expires)
		}
		if deadline != nil {
			out.ExecutionDeadlineAt = timestamppb.New(*deadline)
		}
		resp = out

		if idemKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "acquire worktree lease")
	}
	return connect.NewResponse(resp), nil
}

// RenewWorktreeLease renews an active worktree lease when holder, device, and fencing_token match.
func (s *Server) RenewWorktreeLease(
	ctx context.Context,
	req *connect.Request[hubv1.RenewWorktreeLeaseRequest],
) (*connect.Response[hubv1.RenewWorktreeLeaseResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device actor required to renew worktree lease"))
	}

	worktreeID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetWorktreeId()))
	if err != nil || worktreeID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid worktree_id"))
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	leaseSeconds := req.Msg.GetLeaseSeconds()
	if leaseSeconds == 0 {
		leaseSeconds = defaultLeaseSeconds
	}
	if leaseSeconds < 1 || leaseSeconds > 3600 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("lease_seconds must be between 1 and 3600"))
	}

	var timeoutPtr *int32
	if req.Msg.ExecutionTimeoutSeconds != nil {
		v := req.Msg.GetExecutionTimeoutSeconds()
		if v < 30 || v > 86400 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("execution_timeout_seconds must be between 30 and 86400"))
		}
		timeoutPtr = &v
	}

	leaseOwnerID := strings.TrimSpace(req.Msg.GetLeaseOwnerId())
	if len(leaseOwnerID) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("lease_owner_id exceeds 128 characters"))
	}

	var resp *hubv1.RenewWorktreeLeaseResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if leaseOwnerID != "" {
			var existingOwner *string
			if err := tx.QueryRow(ctx, `SELECT lease_owner_id FROM worktrees WHERE id = $1 FOR UPDATE`, worktreeID).Scan(&existingOwner); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodeNotFound, errors.New("worktree_not_found"))
				}
				return err
			}
			if existingOwner != nil && *existingOwner != "" && *existingOwner != leaseOwnerID {
				resp = &hubv1.RenewWorktreeLeaseResponse{
					Renewed: false,
					Reason:  "lease_owner_mismatch",
				}
				return nil
			}
		}

		var (
			renewed  bool
			token    *int64
			expires  *time.Time
			deadline *time.Time
			reason   string
		)
		const q = `
			SELECT renewed, fencing_token, lease_expires_at, execution_deadline_at, reason
			FROM worktree_lease_renew($1, $2, $3, $4, $5, $6)`
		if err := tx.QueryRow(ctx, q, worktreeID, sessionID, *scope.DeviceID, req.Msg.GetFencingToken(), leaseSeconds, timeoutPtr).Scan(
			&renewed, &token, &expires, &deadline, &reason,
		); err != nil {
			return err
		}
		if reason == "session_not_found" || reason == "worktree_not_found" {
			return connect.NewError(connect.CodeNotFound, errors.New(reason))
		}

		if renewed {
			if _, err := tx.Exec(ctx, `
				UPDATE worktrees
				SET lease_owner_id = COALESCE(NULLIF($2, ''), lease_owner_id),
				    last_heartbeat_at = now()
				WHERE id = $1 AND lease_session_id = $3`,
				worktreeID, leaseOwnerID, sessionID,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE sessions
				SET lease_owner_id = COALESCE(NULLIF($2, ''), lease_owner_id),
				    last_heartbeat_at = now()
				WHERE id = $1`,
				sessionID, leaseOwnerID,
			); err != nil {
				return err
			}
		}

		out := &hubv1.RenewWorktreeLeaseResponse{
			Renewed: renewed,
			Reason:  reason,
		}
		if token != nil {
			out.FencingToken = *token
		}
		if expires != nil {
			out.LeaseExpiresAt = timestamppb.New(*expires)
		}
		if deadline != nil {
			out.ExecutionDeadlineAt = timestamppb.New(*deadline)
		}
		resp = out
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "renew worktree lease")
	}
	return connect.NewResponse(resp), nil
}

// SessionClaim atomically binds a task's active_session_id to a session with execution deadline.
func (s *Server) SessionClaim(
	ctx context.Context,
	req *connect.Request[hubv1.SessionClaimRequest],
) (*connect.Response[hubv1.SessionClaimResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}

	taskID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetTaskId()))
	if err != nil || taskID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	timeoutSeconds := req.Msg.GetExecutionTimeoutSeconds()
	if timeoutSeconds == 0 {
		timeoutSeconds = defaultExecutionTimeoutSeconds
	}
	if timeoutSeconds < 30 || timeoutSeconds > 86400 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("execution_timeout_seconds must be between 30 and 86400"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	reqHash := hashStrings("SessionClaim", taskID.String(), sessionID.String(), uuidPtrStr(scope.DeviceID), fmt.Sprintf("%d", timeoutSeconds))

	var resp *hubv1.SessionClaimResponse
	var claimedFresh bool
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.SessionClaim", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.SessionClaimResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		var (
			claimed    bool
			outTaskID  *uuid.UUID
			deadlineAt *time.Time
			reason     string
			// Capacity counters are surfaced for observability; the claim itself
			// already fails with a *_concurrency_reached reason when they bind.
			workspaceActive int32
			workspaceLimit  int32
			deviceActive    int32
			deviceLimit     int32
		)
		// The guarded claim enforces the same workspace/device capacity gate as
		// an online start, and promotes a queued session to active in the same
		// statement that records the execution deadline. A resident daemon
		// claims queued work through this RPC, so an unguarded claim here would
		// let two daemons exceed max_concurrent_sessions and would leave the
		// session queued (SessionTurnEnd then rejects a non-active session).
		const q = `
			SELECT claimed, task_id, execution_deadline_at, reason,
			       workspace_active, workspace_limit, device_active, device_limit
			FROM session_execution_claim_guarded($1, $2, $3, $4)`
		if err := tx.QueryRow(ctx, q, taskID, sessionID, scope.DeviceID, timeoutSeconds).Scan(
			&claimed, &outTaskID, &deadlineAt, &reason,
			&workspaceActive, &workspaceLimit, &deviceActive, &deviceLimit,
		); err != nil {
			return err
		}
		if reason == "session_not_found" || reason == "task_not_found" {
			return connect.NewError(connect.CodeNotFound, errors.New(reason))
		}

		out := &hubv1.SessionClaimResponse{
			Claimed: claimed,
			TaskId:  uuidPtrStr(outTaskID),
			Reason:  reason,
		}
		if deadlineAt != nil {
			out.ExecutionDeadlineAt = timestamppb.New(*deadlineAt)
		}
		resp = out
		claimedFresh = claimed && reason == "claimed"

		if idemKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "session claim")
	}

	if claimedFresh {
		raw, _ := json.Marshal(struct {
			TaskID    string `json:"task_id"`
			SessionID string `json:"session_id"`
		}{
			TaskID:    taskID.String(),
			SessionID: sessionID.String(),
		})
		_, _ = s.broker.PublishWorkspaceBoardEvent(scope.WorkspaceID.String(), "session_started", raw)
	}
	return connect.NewResponse(resp), nil
}

// approvalWaiterTTLSeconds is the short lease a waiting node refreshes while
// blocked on ApprovalService.Wait. A crash lets it lapse so orphaned approvals
// become resumable quickly, while a healthy waiter is never offered as work.
const approvalWaiterTTLSeconds = 15

// SessionHeartbeat extends a session's execution_deadline_at when still active and unexpired.
func (s *Server) SessionHeartbeat(
	ctx context.Context,
	req *connect.Request[hubv1.SessionHeartbeatRequest],
) (*connect.Response[hubv1.SessionHeartbeatResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	var timeoutPtr *int32
	if req.Msg.ExecutionTimeoutSeconds != nil {
		v := req.Msg.GetExecutionTimeoutSeconds()
		if v < 30 || v > 86400 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("execution_timeout_seconds must be between 30 and 86400"))
		}
		timeoutPtr = &v
	}

	leaseOwnerID := strings.TrimSpace(req.Msg.GetLeaseOwnerId())
	if len(leaseOwnerID) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("lease_owner_id exceeds 128 characters"))
	}

	var waiterBatchID *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetApprovalBatchId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid approval_batch_id"))
		}
		if scope.DeviceID == nil {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("approval waiter heartbeat requires a device"))
		}
		waiterBatchID = &parsed
	}

	var resp *hubv1.SessionHeartbeatResponse
	if err := s.sweepExpiredApprovalWaiters(ctx); err != nil {
		return nil, mapGatewayDBError(err, "sweep expired approval waiters")
	}
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if waiterBatchID != nil {
			// Lock the session and validate the assigned device, waiting
			// status and current pending batch BEFORE any heartbeat metadata
			// mutation. A rejected waiter heartbeat must not extend the
			// deadline, assign an unassigned session or update lease metadata.
			var (
				sessStatus string
				sessDevice *uuid.UUID
			)
			if err := tx.QueryRow(ctx, `
				SELECT status, device_id
				FROM sessions
				WHERE id = $1
				FOR UPDATE`,
				sessionID,
			).Scan(&sessStatus, &sessDevice); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodeNotFound, errors.New("session_not_found"))
				}
				return err
			}
			if sessDevice == nil || *sessDevice != *scope.DeviceID {
				return connect.NewError(connect.CodePermissionDenied,
					errors.New("approval waiter heartbeat requires the session's assigned executing device"))
			}
			var batchPending bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM tool_approvals ta
					JOIN message_blocks mb
					  ON mb.id = ta.message_block_id
					 AND mb.session_id = ta.session_id
					JOIN sessions s ON s.id = ta.session_id
					WHERE ta.session_id = $1
					  AND ta.approval_batch_id = $2
					  AND ta.status = 'pending'
					  AND ta.expires_at > clock_timestamp()
					  AND mb.block_type = 'tool_use'
					  AND mb.message_id = s.head_message_id
				)`, sessionID, *waiterBatchID,
			).Scan(&batchPending); err != nil {
				return err
			}
			if sessStatus != "waiting_approval" || !batchPending {
				// A stale heartbeat from an old/non-current batch must not
				// suppress a newer pause. Remove only the matching stale row
				// and report the non-acceptance without touching session state.
				if _, err := tx.Exec(ctx, `
					DELETE FROM approval_waiters
					WHERE session_id = $1 AND approval_batch_id = $2`,
					sessionID, *waiterBatchID,
				); err != nil {
					return err
				}
				reason := "approval_batch_not_current"
				if sessStatus != "waiting_approval" {
					reason = "session_not_waiting_approval"
				}
				resp = &hubv1.SessionHeartbeatResponse{
					Accepted: false,
					Reason:   reason,
				}
				return nil
			}
		}

		var (
			accepted   bool
			deadlineAt *time.Time
			reason     string
		)
		const q = `
			SELECT accepted, execution_deadline_at, reason
			FROM session_execution_heartbeat($1, $2, $3, $4)`
		var expectedFence *int64
		if req.Msg.ExpectedFencingToken != nil {
			expectedFence = req.Msg.ExpectedFencingToken
		}
		if err := tx.QueryRow(ctx, q, sessionID, scope.DeviceID, timeoutPtr, expectedFence).Scan(
			&accepted, &deadlineAt, &reason,
		); err != nil {
			return err
		}
		if reason == "session_not_found" {
			return connect.NewError(connect.CodeNotFound, errors.New(reason))
		}
		if reason == "stale_fencing_token" {
			resp = &hubv1.SessionHeartbeatResponse{
				Accepted: false,
				Reason:   reason,
			}
			return nil
		}

		if accepted {
			if _, err := tx.Exec(ctx, `
				UPDATE sessions
				SET lease_owner_id = COALESCE(NULLIF($2, ''), lease_owner_id),
				    last_heartbeat_at = now()
				WHERE id = $1`,
				sessionID, leaseOwnerID,
			); err != nil {
				return err
			}
			if waiterBatchID != nil {
				if _, err := tx.Exec(ctx, `
					INSERT INTO approval_waiters (
						session_id, workspace_id, device_id, approval_batch_id, expires_at, updated_at
					)
					SELECT s.id, s.workspace_id, $2, $3,
					       clock_timestamp() + make_interval(secs => $4),
					       clock_timestamp()
					FROM sessions s
					WHERE s.id = $1
					  AND s.status = 'waiting_approval'
					  AND s.device_id = $2
					ON CONFLICT (session_id) DO UPDATE
					SET workspace_id = EXCLUDED.workspace_id,
					    device_id = EXCLUDED.device_id,
					    approval_batch_id = EXCLUDED.approval_batch_id,
					    expires_at = EXCLUDED.expires_at,
					    updated_at = clock_timestamp()`,
					sessionID, scope.DeviceID, *waiterBatchID, approvalWaiterTTLSeconds,
				); err != nil {
					return err
				}
			}
		}

		out := &hubv1.SessionHeartbeatResponse{
			Accepted: accepted,
			Reason:   reason,
		}
		if deadlineAt != nil {
			out.ExecutionDeadlineAt = timestamppb.New(*deadlineAt)
		}
		resp = out
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "session heartbeat")
	}
	return connect.NewResponse(resp), nil
}

// SessionFinish transitions a session to a terminal state, releases matching worktree lease & task claim,
// and forces an immediate flush of any buffered blocks for the session.
// When called by a device actor on a session with an active fencing token epoch, expected_fencing_token is enforced.
func (s *Server) SessionFinish(
	ctx context.Context,
	req *connect.Request[hubv1.SessionFinishRequest],
) (*connect.Response[hubv1.SessionFinishResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	termStatus, err := terminalStatusToDB(req.Msg.GetTerminalStatus())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}
	var termReason *string
	if r := strings.TrimSpace(req.Msg.GetTerminalReason()); r != "" {
		redacted, _ := protocol.RedactText(r)
		termReason = &redacted
	}

	var expectedTok *int64
	if req.Msg.ExpectedFencingToken != nil {
		v := req.Msg.GetExpectedFencingToken()
		expectedTok = &v
	}

	// Best-effort force flush any buffered streaming blocks before finishing session.
	_, _ = s.flusher.FlushAndEvictSession(ctx, sessionID)

	reqHash := hashStrings("SessionFinish", sessionID.String(), termStatus, derefStr(termReason), uuidPtrStr(scope.DeviceID), fmt.Sprintf("%v", expectedTok))

	var resp *hubv1.SessionFinishResponse
	var (
		prevStatusStr string
		newStatusStr  string
		headMsgID     *uuid.UUID
		taskReleased  bool
		pendingEvents []orchestrator.PendingBoardEvent
	)
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.SessionFinish", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.SessionFinishResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		// Explicitly enforce expected_fencing_token when device actor has an active epoch.
		var curStatus string
		var curFence *int64
		var curHead *uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT status, execution_fencing_token, head_message_id
			FROM sessions
			WHERE id = $1
			FOR UPDATE`,
			sessionID,
		).Scan(&curStatus, &curFence, &curHead); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session_not_found"))
			}
			return err
		}
		headMsgID = curHead

		// Terminal replay wins over fencing: a finished session must return its
		// cached terminal state even when the caller's epoch token is stale or
		// omitted. Fencing only guards the live transition.
		if !isTerminalSessionStatus(curStatus) {
			if scope.DeviceID != nil && curFence != nil && expectedTok == nil {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("expected_fencing_token is required for active epoch"))
			}
			if expectedTok != nil && (curFence == nil || *curFence != *expectedTok) {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("stale_fencing_token"))
			}
		}

		if s.board != nil {
			res, events, err := s.board.FinishTaskSessionTx(ctx, tx, *scope.WorkspaceID, sessionID, termStatus, derefStr(termReason), scope.DeviceID, expectedTok)
			if err != nil {
				return err
			}
			switch res.Reason {
			case "session_not_found":
				return connect.NewError(connect.CodeNotFound, errors.New(res.Reason))
			case "actor_device_mismatch":
				return connect.NewError(connect.CodePermissionDenied, errors.New(res.Reason))
			case "epoch_required", "stale_fencing_token":
				return connect.NewError(connect.CodeFailedPrecondition, errors.New(res.Reason))
			}
			pendingEvents = events
			taskReleased = res.TaskReleased
			prevStatusStr = res.PreviousStatus
			newStatusStr = res.Status
			out := &hubv1.SessionFinishResponse{
				Transitioned:    res.Transitioned,
				PreviousStatus:  res.PreviousStatus,
				Status:          res.Status,
				AlreadyTerminal: res.AlreadyTerminal,
				LeaseReleased:   res.LeaseReleased,
				TaskReleased:    res.TaskReleased,
				Reason:          res.Reason,
			}
			if res.TerminalAt != nil {
				out.TerminalAt = timestamppb.New(*res.TerminalAt)
			}
			resp = out
		} else {
			var (
				transitioned    bool
				prevStatus      *string
				status          *string
				alreadyTerminal bool
				leaseReleased   bool
				tskReleased     bool
				terminalAt      *time.Time
				reason          string
			)
			const q = `
				SELECT transitioned, previous_status, status, already_terminal, lease_released, task_released, terminal_at, reason
				FROM session_execution_finish($1, $2, $3, $4, $5)`
			if err := tx.QueryRow(ctx, q, sessionID, termStatus, termReason, scope.DeviceID, expectedTok).Scan(
				&transitioned, &prevStatus, &status, &alreadyTerminal, &leaseReleased, &tskReleased, &terminalAt, &reason,
			); err != nil {
				return err
			}
			if reason == "session_not_found" {
				return connect.NewError(connect.CodeNotFound, errors.New(reason))
			}
			if reason == "actor_device_mismatch" {
				return connect.NewError(connect.CodePermissionDenied, errors.New(reason))
			}
			if reason == "epoch_required" || reason == "stale_fencing_token" {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New(reason))
			}

			out := &hubv1.SessionFinishResponse{
				Transitioned:    transitioned,
				PreviousStatus:  derefStr(prevStatus),
				Status:          derefStr(status),
				AlreadyTerminal: alreadyTerminal,
				LeaseReleased:   leaseReleased,
				TaskReleased:    tskReleased,
				Reason:          reason,
			}
			if terminalAt != nil {
				out.TerminalAt = timestamppb.New(*terminalAt)
			}
			resp = out
			prevStatusStr = derefStr(prevStatus)
			newStatusStr = derefStr(status)
			taskReleased = tskReleased
		}

		if err := deleteApprovalWaiterTx(ctx, tx, sessionID); err != nil {
			return err
		}
		if idemKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "session finish")
	}

	if resp.Transitioned {
		if s.board != nil && len(pendingEvents) > 0 {
			s.board.PublishEvents(ctx, *scope.WorkspaceID, pendingEvents)
		}
		_, _ = s.broker.PublishSessionStatus(sessionID.String(), &hubv1.SessionStatusEvent{
			PreviousStatus: dbSessionStatusToProto(prevStatusStr),
			NewStatus:      dbSessionStatusToProto(newStatusStr),
			Reason:         resp.Reason,
			HeadMessageId:  uuidPtrStr(headMsgID),
		})
		if taskReleased {
			raw, _ := json.Marshal(struct {
				SessionID string `json:"session_id"`
				Status    string `json:"status"`
			}{
				SessionID: sessionID.String(),
				Status:    newStatusStr,
			})
			_, _ = s.broker.PublishWorkspaceBoardEvent(scope.WorkspaceID.String(), "session_"+newStatusStr, raw)
		}
		// Post-commit completion hook (e.g. durable memory enqueue). The hook is
		// contractually non-blocking and fail-open: memory extraction must never
		// affect the SessionFinish outcome.
		if s.onSessionCompleted != nil {
			s.onSessionCompleted(ctx, sessionID)
		}
	}
	return connect.NewResponse(resp), nil
}

func isTerminalSessionStatus(status string) bool {
	switch status {
	case "completed", "failed", "aborted", "archived":
		return true
	default:
		return false
	}
}

// enforceCheckpointFencing binds checkpoint mutations to the current lease epoch.
// A session with an active epoch must supply the matching token; treating a zero
// token as "no fencing requested" would let a stale holder write checkpoints or
// roll the head back after another worker acquired the lease.
func enforceCheckpointFencing(requestToken int64, sessionFence *int64) error {
	if sessionFence == nil {
		// Unfenced legacy/user-only session: no epoch to protect.
		return nil
	}
	if requestToken == 0 {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("fencing_token is required for active epoch"))
	}
	if requestToken != *sessionFence {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("stale_fencing_token"))
	}
	return nil
}

// ReportDeviceEndpoints upserts WireGuard-reachable endpoints and capability metadata for the authenticated device.
func (s *Server) ReportDeviceEndpoints(
	ctx context.Context,
	req *connect.Request[hubv1.ReportDeviceEndpointsRequest],
) (*connect.Response[hubv1.ReportDeviceEndpointsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok || scope.DeviceID == nil || *scope.DeviceID == uuid.Nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated device actor required"))
	}

	protoVer := strings.TrimSpace(req.Msg.GetProtocolVersion())
	if len(protoVer) > 32 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("protocol_version exceeds 32 characters"))
	}
	builtinKeys := req.Msg.GetSupportedBuiltinKeys()
	if builtinKeys == nil {
		builtinKeys = []string{}
	}

	type preparedEndpoint struct {
		serviceType  string
		protocol     string
		port         int32
		basePath     string
		capabilities []byte
		healthStatus string
	}
	prepared := make([]preparedEndpoint, 0, len(req.Msg.GetEndpoints()))
	for _, ep := range req.Msg.GetEndpoints() {
		svcType, err := serviceTypeToDB(ep.GetServiceType())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		epProto, err := endpointProtocolToDB(ep.GetProtocol())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if ep.GetPort() < 1 || ep.GetPort() > 65535 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("endpoint port must be between 1 and 65535"))
		}
		basePath := strings.TrimSpace(ep.GetBasePath())
		if len(basePath) > 128 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("base_path exceeds 128 characters"))
		}
		caps := []byte("{}")
		if raw := strings.TrimSpace(ep.GetCapabilitiesJson()); raw != "" {
			if !json.Valid([]byte(raw)) {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("capabilities_json must be valid JSON"))
			}
			caps, _ = protocol.RedactJSON([]byte(raw))
		}
		health := endpointHealthToDB(ep.GetHealthStatus())

		prepared = append(prepared, preparedEndpoint{
			serviceType:  svcType,
			protocol:     epProto,
			port:         ep.GetPort(),
			basePath:     basePath,
			capabilities: caps,
			healthStatus: health,
		})
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	var outEndpoints []*hubv1.DeviceEndpoint
	var resp *hubv1.ReportDeviceEndpointsResponse
	now := s.now().UTC()
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var devStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM devices WHERE id = $1 FOR UPDATE`, *scope.DeviceID).Scan(&devStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
			}
			return err
		}
		if devStatus == "revoked" {
			return connect.NewError(connect.CodePermissionDenied, errors.New("device is revoked"))
		}

		// hub_idempotency_keys is workspace-scoped. Device bootstrap reports may
		// arrive without an X-Workspace-Id; those stay naturally idempotent
		// because every endpoint write is an UPSERT keyed by
		// (device_id, port, base_path).
		if idemKey != "" && scope.WorkspaceID != nil {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.ReportDeviceEndpoints", hashStrings("ReportDeviceEndpoints", scope.DeviceID.String(), protoVer, strings.Join(builtinKeys, ",")))
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.ReportDeviceEndpointsResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		if _, err := tx.Exec(ctx, `
			UPDATE devices
			SET protocol_version       = COALESCE(NULLIF($2, ''), protocol_version),
			    supported_builtin_keys = $3,
			    last_seen_at           = now(),
			    status                 = CASE WHEN status = 'offline' THEN 'online' ELSE status END
			WHERE id = $1`,
			*scope.DeviceID, protoVer, builtinKeys,
		); err != nil {
			return err
		}

		const qUpsert = `
			INSERT INTO device_endpoints (
				device_id, service_type, protocol, port, base_path,
				capabilities, health_status, last_health_check_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6::jsonb, $7, now()
			)
			ON CONFLICT (device_id, port, base_path) DO UPDATE
			SET service_type         = EXCLUDED.service_type,
			    protocol             = EXCLUDED.protocol,
			    capabilities         = EXCLUDED.capabilities,
			    health_status        = EXCLUDED.health_status,
			    last_health_check_at = now()
			RETURNING
				id, device_id, service_type, protocol, port, base_path,
				capabilities, health_status, last_health_check_at, updated_at`

		for _, ep := range prepared {
			var (
				id               uuid.UUID
				devID            uuid.UUID
				svcType, epProto string
				port             int32
				basePath         string
				capsJSON         []byte
				healthStatus     string
				lastCheckAt      *time.Time
				updatedAt        time.Time
			)
			if err := tx.QueryRow(
				ctx, qUpsert,
				*scope.DeviceID, ep.serviceType, ep.protocol, ep.port, ep.basePath,
				ep.capabilities, ep.healthStatus,
			).Scan(
				&id, &devID, &svcType, &epProto, &port, &basePath,
				&capsJSON, &healthStatus, &lastCheckAt, &updatedAt,
			); err != nil {
				return err
			}
			pbEP := &hubv1.DeviceEndpoint{
				Id:               id.String(),
				DeviceId:         devID.String(),
				ServiceType:      dbServiceTypeToProto(svcType),
				Protocol:         dbEndpointProtocolToProto(epProto),
				Port:             port,
				BasePath:         basePath,
				CapabilitiesJson: string(capsJSON),
				HealthStatus:     dbEndpointHealthToProto(healthStatus),
				UpdatedAt:        timestamppb.New(updatedAt),
			}
			if lastCheckAt != nil {
				pbEP.LastHealthCheckAt = timestamppb.New(*lastCheckAt)
			}
			outEndpoints = append(outEndpoints, pbEP)
		}
		resp = &hubv1.ReportDeviceEndpointsResponse{
			Endpoints: outEndpoints,
			UpdatedAt: timestamppb.New(now),
		}
		if idemKey != "" && scope.WorkspaceID != nil {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			return s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload)
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "report device endpoints")
	}

	return connect.NewResponse(resp), nil
}

// StreamChat delegates bidirectional chat streaming to the injectable ChatStreamer (#13).
func (s *Server) StreamChat(
	ctx context.Context,
	stream *connect.BidiStream[hubv1.StreamChatRequest, hubv1.StreamChatResponse],
) error {
	if s.chatStreamer == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("StreamChat handler is not configured"))
	}
	ctx, span := s.tracer.Start(ctx, "hub.llm.stream_chat", trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()
	err := s.chatStreamer.StreamChat(ctx, stream)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

// PushMessageBlocks ingests incremental or final message blocks, enforces fencing_token & idempotency_key,
// fans out live BlockDeltaEvents via PubSub, and buffers persistence through Flusher (500ms-1s throttled UPSERT,
// forced immediate flush on block completion or terminal message status).
func (s *Server) PushMessageBlocks(
	ctx context.Context,
	req *connect.Request[hubv1.PushMessageBlocksRequest],
) (*connect.Response[hubv1.PushMessageBlocksResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if idemKey == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key is required"))
	}
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	blocks := req.Msg.GetBlocks()
	if len(blocks) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("at least one message block is required"))
	}

	type parsedBlock struct {
		messageID       uuid.UUID
		parentMessageID *uuid.UUID
		seqIndex        int32
		blockType       protocol.BlockType
		content         string
		payloadJSON     []byte
		toolID          *uuid.UUID
		toolCallID      string
		attachmentID    *uuid.UUID
		isFinal         bool
		msgRole         string
		msgStatus       string
		pbBlockType     hubv1.BlockType
	}

	var expectedHeadID *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetExpectedHeadMessageId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid expected_head_message_id"))
		}
		expectedHeadID = &parsed
	}

	parsedBlocks := make([]parsedBlock, 0, len(blocks))
	hashBuilder := strings.Builder{}
	hashBuilder.WriteString(sessionID.String())
	hashBuilder.WriteString(fmt.Sprintf("|%d|", req.Msg.GetFencingToken()))
	hashBuilder.WriteString("|expected-head:" + strings.TrimSpace(req.Msg.GetExpectedHeadMessageId()) + "|")

	for idx, b := range blocks {
		msgID, err := uuid.Parse(strings.TrimSpace(b.GetMessageId()))
		if err != nil || msgID == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: invalid message_id", idx))
		}
		if b.GetSeqIndex() < 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: seq_index must be >= 0", idx))
		}
		bt, err := protoBlockTypeToProtocol(b.GetBlockType())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: %w", idx, err))
		}

		var parentID *uuid.UUID
		if raw := strings.TrimSpace(b.GetParentMessageId()); raw != "" {
			p, err := uuid.Parse(raw)
			if err != nil || p == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: invalid parent_message_id", idx))
			}
			parentID = &p
		}
		var toolID *uuid.UUID
		if raw := strings.TrimSpace(b.GetToolId()); raw != "" {
			t, err := uuid.Parse(raw)
			if err != nil || t == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: invalid tool_id", idx))
			}
			toolID = &t
		}
		var attID *uuid.UUID
		if raw := strings.TrimSpace(b.GetAttachmentId()); raw != "" {
			a, err := uuid.Parse(raw)
			if err != nil || a == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: invalid attachment_id", idx))
			}
			attID = &a
		}

		payloadBytes := []byte("{}")
		if raw := strings.TrimSpace(b.GetPayloadJson()); raw != "" {
			if !json.Valid([]byte(raw)) {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: payload_json must be valid JSON", idx))
			}
			payloadBytes = []byte(raw)
		}

		msgRole := "assistant"
		if b.GetMessageRole() != hubv1.MessageRole_MESSAGE_ROLE_UNSPECIFIED {
			msgRole, err = protoMessageRoleToDB(b.GetMessageRole())
			if err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: %w", idx, err))
			}
		}

		msgStatus := "streaming"
		if b.GetMessageStatus() != hubv1.MessageStatus_MESSAGE_STATUS_UNSPECIFIED {
			msgStatus, err = protoMessageStatusToDB(b.GetMessageStatus())
			if err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: %w", idx, err))
			}
		} else if b.GetIsFinal() {
			msgStatus = "completed"
		}

		redactedContent, _ := protocol.RedactText(b.GetContent())
		redactedPayload, _ := protocol.RedactJSON(payloadBytes)

		parsedBlocks = append(parsedBlocks, parsedBlock{
			messageID:       msgID,
			parentMessageID: parentID,
			seqIndex:        b.GetSeqIndex(),
			blockType:       bt,
			content:         redactedContent,
			payloadJSON:     redactedPayload,
			toolID:          toolID,
			toolCallID:      strings.TrimSpace(b.GetToolCallId()),
			attachmentID:    attID,
			isFinal:         b.GetIsFinal(),
			msgRole:         msgRole,
			msgStatus:       msgStatus,
			pbBlockType:     b.GetBlockType(),
		})
		fmt.Fprintf(&hashBuilder, "%s:%d:%s:%s:%s:%v:%s|", msgID, b.GetSeqIndex(), bt, redactedContent, redactedPayload, b.GetIsFinal(), msgStatus)
	}

	reqSum := sha256.Sum256([]byte(hashBuilder.String()))
	reqHash := hex.EncodeToString(reqSum[:])

	var deduplicated bool
	var acceptedCount int32
	var forceFlushMessages []uuid.UUID
	var cachedResp *hubv1.PushMessageBlocksResponse
	var persistedBlocks []*hubv1.PersistedMessageBlock

	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.PushMessageBlocks", reqHash)
		if err != nil {
			return err
		}
		if hit {
			var out hubv1.PushMessageBlocksResponse
			if err := protojson.Unmarshal(cached, &out); err != nil {
				return err
			}
			out.Deduplicated = true
			cachedResp = &out
			deduplicated = true
			return nil
		}

		var (
			sessStatus string
			sessDevice *uuid.UUID
			sessFence  *int64
			worktreeID *uuid.UUID
			headMsgID  *uuid.UUID
		)
		const qSess = `
			SELECT status, device_id, execution_fencing_token, worktree_id, head_message_id
			FROM sessions
			WHERE id = $1
			FOR UPDATE`
		if err := tx.QueryRow(ctx, qSess, sessionID).Scan(&sessStatus, &sessDevice, &sessFence, &worktreeID, &headMsgID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if sessStatus == "completed" || sessStatus == "failed" || sessStatus == "aborted" || sessStatus == "archived" {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session is terminal (%s)", sessStatus))
		}
		if scope.DeviceID != nil && sessDevice != nil && *sessDevice != *scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("device does not own session"))
		}

		// Enforce fencing_token whenever an epoch is active or worktree-bound device pushes blocks.
		reqFence := req.Msg.GetFencingToken()
		if sessFence != nil {
			if reqFence != *sessFence {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("stale or missing fencing_token"))
			}
		} else {
			if reqFence != 0 {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("unexpected fencing_token on unfenced session"))
			}
			if scope.DeviceID != nil && worktreeID != nil {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("worktree lease fencing_token required"))
			}
		}
		if expectedHeadID != nil {
			if headMsgID == nil || *headMsgID != *expectedHeadID {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("conversation_head_moved: session head no longer matches expected_head_message_id"))
			}
		}

		seenMsgs := make(map[uuid.UUID]struct{})
		var latestMsgID *uuid.UUID
		for _, pb := range parsedBlocks {
			if _, ok := seenMsgs[pb.messageID]; !ok {
				seenMsgs[pb.messageID] = struct{}{}
				parent := pb.parentMessageID
				if parent == nil {
					parent = headMsgID
				}
				if err := upsertMessageTx(ctx, tx, sessionID, *scope.WorkspaceID, scope.DeviceID, scope.UserID, messageUpsert{
					ID:       pb.messageID,
					ParentID: parent,
					Role:     pb.msgRole,
					Status:   pb.msgStatus,
				}); err != nil {
					return err
				}
				idCopy := pb.messageID
				latestMsgID = &idCopy
				headMsgID = &idCopy
			} else if pb.msgStatus != "streaming" {
				if err := advanceMessageStatusTx(ctx, tx, sessionID, pb.messageID, pb.msgStatus); err != nil {
					return err
				}
			}

			if pb.msgStatus != "streaming" {
				forceFlushMessages = append(forceFlushMessages, pb.messageID)
			}
		}

		if latestMsgID != nil {
			if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, *latestMsgID); err != nil {
				return err
			}
		}

		// Persist block rows in the same transaction so callers (agent-node tool
		// approvals) can reference real message_blocks.id values. The Flusher still
		// performs the throttled accumulated upsert afterwards; for non-final
		// (streaming) deltas we never overwrite already-accumulated content.
		persistedBlocks = make([]*hubv1.PersistedMessageBlock, 0, len(parsedBlocks))
		for _, pb := range parsedBlocks {
			idem := perBlockIdempotencyKey(idemKey, pb.messageID, pb.seqIndex)
			blockID, err := upsertMessageBlockRowTx(ctx, tx, sessionID, *scope.WorkspaceID, messageBlockUpsert{
				MessageID:    pb.messageID,
				SeqIndex:     pb.seqIndex,
				BlockType:    string(pb.blockType),
				Content:      pb.content,
				PayloadJSON:  pb.payloadJSON,
				ToolID:       pb.toolID,
				ToolCallID:   pb.toolCallID,
				AttachmentID: pb.attachmentID,
				IsFinal:      pb.isFinal,
			}, idem)
			if err != nil {
				return err
			}
			persistedBlocks = append(persistedBlocks, &hubv1.PersistedMessageBlock{
				BlockId:    blockID.String(),
				MessageId:  pb.messageID.String(),
				SeqIndex:   pb.seqIndex,
				IsFinal:    pb.isFinal,
				ToolCallId: pb.toolCallID,
			})
		}

		acceptedCount = int32(len(parsedBlocks))
		now := s.now().UTC()
		out := &hubv1.PushMessageBlocksResponse{
			AcceptedCount:   acceptedCount,
			Deduplicated:    false,
			PersistedAt:     timestamppb.New(now),
			PersistedBlocks: persistedBlocks,
		}
		payload, err := protojson.Marshal(out)
		if err != nil {
			return err
		}
		if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
			return err
		}
		cachedResp = out
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "push message blocks")
	}

	// Feed blocks into Flusher (throttled UPSERT, forced on block completion/status transition)
	// and fan out live BlockDeltaEvents over PubSub. finalOnly is used on the idempotent
	// retry path: the response is deduplicated, but a previous attempt may have committed
	// the transaction and crashed before publishing, so re-publish the terminal block
	// (and re-persist) instead of silently skipping the broadcast forever.
	ingest := func(finalOnly bool) error {
		for _, pb := range parsedBlocks {
			delta := protocol.BlockDelta{
				MessageID:    pb.messageID,
				SeqIndex:     pb.seqIndex,
				BlockType:    pb.blockType,
				ToolID:       pb.toolID,
				ToolCallID:   pb.toolCallID,
				AttachmentID: pb.attachmentID,
				Completed:    pb.isFinal,
			}
			switch pb.blockType {
			case protocol.BlockTypeText:
				delta.TextDelta = pb.content
			case protocol.BlockTypeThinking:
				delta.TextDelta = pb.content
				delta.PayloadPatch = pb.payloadJSON
			default:
				delta.TextDelta = pb.content
				delta.PayloadPatch = pb.payloadJSON
			}

			if finalOnly && !pb.isFinal {
				continue
			}
			if _, err := s.flusher.Push(ctx, scope, *scope.WorkspaceID, sessionID, idemKey, delta); err != nil {
				return mapGatewayDBError(err, "buffer/flush message block")
			}

			_, _ = s.broker.PublishSessionDelta(sessionID.String(), &hubv1.BlockDeltaEvent{
				MessageId:    pb.messageID.String(),
				SeqIndex:     pb.seqIndex,
				BlockType:    pb.pbBlockType,
				ContentDelta: pb.content,
				PayloadJson:  string(pb.payloadJSON),
				ToolCallId:   pb.toolCallID,
				IsFinal:      pb.isFinal,
				Role:         dbMessageRoleToProto(pb.msgRole),
			})
		}

		seenFlush := make(map[uuid.UUID]struct{})
		for _, mid := range forceFlushMessages {
			if _, ok := seenFlush[mid]; ok {
				continue
			}
			seenFlush[mid] = struct{}{}
			// Terminal messages are gone from this connection: flush and evict the
			// in-memory assembler entry so streaming sessions cannot leak memory.
			if _, err := s.flusher.FlushAndEvictMessage(ctx, mid); err != nil {
				return mapGatewayDBError(err, "force flush message blocks")
			}
		}
		return nil
	}

	if err := ingest(deduplicated); err != nil {
		return nil, err
	}

	return connect.NewResponse(cachedResp), nil
}

// CreateCheckpoint persists a code + conversation branch checkpoint per ADR-0015.
func (s *Server) CreateCheckpoint(
	ctx context.Context,
	req *connect.Request[hubv1.CreateCheckpointRequest],
) (*connect.Response[hubv1.CreateCheckpointResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	messageID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetMessageId()))
	if err != nil || messageID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid message_id"))
	}

	worktreeID, err := parseOptionalUUID(req.Msg.GetWorktreeId(), "worktree_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	parentCPID, err := parseOptionalUUID(req.Msg.GetParentCheckpointId(), "parent_checkpoint_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	diffAttID, err := parseOptionalUUID(req.Msg.GetDiffAttachmentId(), "diff_attachment_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	bundleAttID, err := parseOptionalUUID(req.Msg.GetBundleAttachmentId(), "bundle_attachment_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	compactedSnapID, err := parseOptionalUUID(req.Msg.GetCompactedUpToMessageIdSnapshot(), "compacted_up_to_message_id_snapshot")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	agentStateBytes := []byte("{}")
	if raw := strings.TrimSpace(req.Msg.GetAgentStateJson()); raw != "" {
		if !json.Valid([]byte(raw)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("agent_state_json must be valid JSON"))
		}
		agentStateBytes, _ = protocol.RedactJSON([]byte(raw))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	var summarySnap *string
	if raw := req.Msg.GetSessionSummarySnapshot(); raw != "" {
		redacted, _ := protocol.RedactText(raw)
		summarySnap = &redacted
	}

	if req.Msg.GetFencingToken() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("fencing_token must be non-negative"))
	}

	reqHash := hashStrings("CreateCheckpoint", scope.WorkspaceID.String(), sessionID.String(), messageID.String(), req.Msg.GetLabel(), req.Msg.GetGitHeadSha(), req.Msg.GetGitTreeSha())

	var resp *hubv1.CreateCheckpointResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.CreateCheckpoint", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.CreateCheckpointResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		var sessFence *int64
		var sessSummary *string
		var sessCompacted *uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT execution_fencing_token, summary, compacted_up_to_message_id
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			sessionID, *scope.WorkspaceID,
		).Scan(&sessFence, &sessSummary, &sessCompacted); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}

		if err := enforceCheckpointFencing(req.Msg.GetFencingToken(), sessFence); err != nil {
			return err
		}

		if summarySnap == nil && sessSummary != nil {
			summarySnap = sessSummary
		}
		if compactedSnapID == nil && sessCompacted != nil {
			compactedSnapID = sessCompacted
		}

		cpID := uuid.New()
		if v7, err := uuid.NewV7(); err == nil {
			cpID = v7
		}
		gitRefName := nullableStr(req.Msg.GetGitRefName())
		if gitRefName == nil && req.Msg.GetGitTreeSha() != "" {
			ref := "refs/agent-checkpoints/" + cpID.String()
			gitRefName = &ref
		}

		cp, err := insertCheckpointTx(ctx, tx, insertCheckpointParams{
			ID:                             cpID,
			WorkspaceID:                    *scope.WorkspaceID,
			SessionID:                      sessionID,
			MessageID:                      messageID,
			WorktreeID:                     worktreeID,
			ParentCheckpointID:             parentCPID,
			Label:                          nullableStr(req.Msg.GetLabel()),
			GitHeadSHA:                     nullableStr(req.Msg.GetGitHeadSha()),
			GitTreeSHA:                     nullableStr(req.Msg.GetGitTreeSha()),
			GitRefName:                     gitRefName,
			DiffAttachmentID:               diffAttID,
			AgentState:                     agentStateBytes,
			GitBranchName:                  nullableStr(req.Msg.GetGitBranchName()),
			GitHeadDetached:                req.Msg.GetGitHeadDetached(),
			GitStageTreeSHA:                nullableStr(req.Msg.GetGitStageTreeSha()),
			IsSafetySnapshot:               req.Msg.GetIsSafetySnapshot(),
			SessionSummarySnapshot:         summarySnap,
			CompactedUpToMessageIDSnapshot: compactedSnapID,
			BundleAttachmentID:             bundleAttID,
		})
		if err != nil {
			return err
		}

		resp = &hubv1.CreateCheckpointResponse{Checkpoint: cp}
		if idemKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "create checkpoint")
	}
	return connect.NewResponse(resp), nil
}

// requireCheckpointWriteTx fails closed for viewers and read-only devices
// before any session/checkpoint details are read. It is evaluated inside the
// scoped transaction so app_can_write_workspace sees the same RLS GUCs.
func requireCheckpointWriteTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) error {
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT app_can_write_workspace($1)::boolean`, workspaceID).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return connect.NewError(connect.CodePermissionDenied, errors.New("workspace write permission required"))
	}
	return nil
}

// PreflightRestoreCheckpoint performs the non-mutating authorization, session
// state, checkpoint identity and fencing checks that RestoreCheckpoint will
// enforce. It writes nothing and publishes no events so Desktop can reject an
// ineligible restore before touching local worktree files.
func (s *Server) PreflightRestoreCheckpoint(
	ctx context.Context,
	req *connect.Request[hubv1.PreflightRestoreCheckpointRequest],
) (*connect.Response[hubv1.PreflightRestoreCheckpointResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	checkpointID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetCheckpointId()))
	if err != nil || checkpointID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid checkpoint_id"))
	}
	requestedWorktree, err := parseOptionalUUID(req.Msg.GetWorktreeId(), "worktree_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if req.Msg.GetFencingToken() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("fencing_token must be non-negative"))
	}

	var resp *hubv1.PreflightRestoreCheckpointResponse
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireCheckpointWriteTx(ctx, tx, *scope.WorkspaceID); err != nil {
			return err
		}
		var (
			currentStatus string
			sessWorktree  *uuid.UUID
			sessHeadMsg   *uuid.UUID
			sessFence     *int64
		)
		if err := tx.QueryRow(ctx, `
			SELECT status, worktree_id, head_message_id, execution_fencing_token
			FROM sessions
			WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		).Scan(&currentStatus, &sessWorktree, &sessHeadMsg, &sessFence); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if isTerminalSessionStatus(currentStatus) {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("cannot restore a checkpoint into terminal session (%s)", currentStatus))
		}
		if err := enforceCheckpointFencing(req.Msg.GetFencingToken(), sessFence); err != nil {
			return err
		}
		cp, _, _, _, err := getCheckpointTx(ctx, tx, checkpointID, sessionID, *scope.WorkspaceID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("checkpoint not found"))
			}
			return err
		}
		cpWorktreeID, err := parseOptionalUUID(cp.GetWorktreeId(), "checkpoint worktree_id")
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("checkpoint has an invalid worktree id"))
		}
		if cpWorktreeID != nil && sessWorktree != nil && *cpWorktreeID != *sessWorktree {
			return connect.NewError(connect.CodeFailedPrecondition,
				errors.New("checkpoint belongs to a different worktree than the session"))
		}
		if requestedWorktree != nil {
			if sessWorktree != nil && *requestedWorktree != *sessWorktree {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("requested worktree does not belong to the session"))
			}
			if cpWorktreeID != nil && *requestedWorktree != *cpWorktreeID {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("checkpoint does not belong to the requested worktree"))
			}
		}
		worktreeID := uuidPtrStr(sessWorktree)
		if worktreeID == "" {
			worktreeID = uuidPtrStr(cpWorktreeID)
		}
		resp = &hubv1.PreflightRestoreCheckpointResponse{
			Checkpoint:               cp,
			CurrentHeadMessageId:     uuidPtrStr(sessHeadMsg),
			SessionStatus:            currentStatus,
			WorktreeId:               worktreeID,
			RestoreScope:             hubv1.CheckpointRestoreScope_CHECKPOINT_RESTORE_SCOPE_CONVERSATION_ONLY,
			WorktreeRestoreSupported: false,
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "preflight restore checkpoint")
	}
	return connect.NewResponse(resp), nil
}

// RestoreCheckpoint performs a non-destructive branch switch per ADR-0015:
// it NEVER deletes messages, switches sessions.head_message_id to the checkpoint's message_id,
// optionally records a safety snapshot of the pre-restore head, and restores summary +
// compacted_up_to_message_id when rolling back earlier than the compaction watermark.
func (s *Server) RestoreCheckpoint(
	ctx context.Context,
	req *connect.Request[hubv1.RestoreCheckpointRequest],
) (*connect.Response[hubv1.RestoreCheckpointResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	checkpointID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetCheckpointId()))
	if err != nil || checkpointID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid checkpoint_id"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	if req.Msg.GetFencingToken() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("fencing_token must be non-negative"))
	}
	if req.Msg.GetRestoreScope() == hubv1.CheckpointRestoreScope_CHECKPOINT_RESTORE_SCOPE_CONVERSATION_AND_WORKTREE {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("Hub RestoreCheckpoint supports conversation-only rewind; worktree restore is disabled"))
	}

	reqHash := hashStrings("RestoreCheckpoint", scope.WorkspaceID.String(), sessionID.String(), checkpointID.String(), fmt.Sprintf("%d:%v", req.Msg.GetFencingToken(), req.Msg.GetCreateSafetySnapshot()))

	var resp *hubv1.RestoreCheckpointResponse
	var currentStatus string
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireCheckpointWriteTx(ctx, tx, *scope.WorkspaceID); err != nil {
			return err
		}
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.RestoreCheckpoint", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.RestoreCheckpointResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		var (
			sessWorktreeID *uuid.UUID
			sessHeadMsgID  *uuid.UUID
			sessSummary    *string
			sessCompacted  *uuid.UUID
			sessFence      *int64
		)
		if err := tx.QueryRow(ctx, `
			SELECT status, worktree_id, head_message_id, summary, compacted_up_to_message_id, execution_fencing_token
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			sessionID, *scope.WorkspaceID,
		).Scan(&currentStatus, &sessWorktreeID, &sessHeadMsgID, &sessSummary, &sessCompacted, &sessFence); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if isTerminalSessionStatus(currentStatus) {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("cannot restore a checkpoint into terminal session (%s)", currentStatus))
		}
		if err := enforceCheckpointFencing(req.Msg.GetFencingToken(), sessFence); err != nil {
			return err
		}

		cp, cpMsgID, cpSummarySnap, cpCompactedSnap, err := getCheckpointTx(ctx, tx, checkpointID, sessionID, *scope.WorkspaceID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("checkpoint not found"))
			}
			return err
		}
		if cpWorktreeID, err := parseOptionalUUID(cp.GetWorktreeId(), "checkpoint worktree_id"); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("checkpoint has an invalid worktree id"))
		} else if cpWorktreeID != nil && sessWorktreeID != nil && *cpWorktreeID != *sessWorktreeID {
			return connect.NewError(connect.CodeFailedPrecondition,
				errors.New("checkpoint belongs to a different worktree than the session"))
		}

		// Optionally create a safety snapshot checkpoint pointing at the pre-restore head before switching.
		if req.Msg.GetCreateSafetySnapshot() && sessHeadMsgID != nil && *sessHeadMsgID != cpMsgID {
			safetyID := uuid.New()
			if v7, err := uuid.NewV7(); err == nil {
				safetyID = v7
			}
			safetyLabel := "auto-safety-before-restore"
			if _, err := insertCheckpointTx(ctx, tx, insertCheckpointParams{
				ID:                             safetyID,
				WorkspaceID:                    *scope.WorkspaceID,
				SessionID:                      sessionID,
				MessageID:                      *sessHeadMsgID,
				WorktreeID:                     sessWorktreeID,
				ParentCheckpointID:             &checkpointID,
				Label:                          &safetyLabel,
				AgentState:                     []byte("{}"),
				IsSafetySnapshot:               true,
				SessionSummarySnapshot:         sessSummary,
				CompactedUpToMessageIDSnapshot: sessCompacted,
			}); err != nil {
				return err
			}
		}

		// Determine whether restoring to cpMsgID rolls back earlier than (or off the branch of)
		// sessions.compacted_up_to_message_id.
		shouldRestoreSummary := false
		if sessCompacted != nil && cpMsgID != *sessCompacted {
			isAncestor, err := isMessageAncestorTx(ctx, tx, sessionID, cpMsgID, *sessCompacted)
			if err != nil {
				return err
			}
			if !isAncestor {
				shouldRestoreSummary = true
			}
		}

		var (
			newHead      *uuid.UUID
			newSummary   *string
			newCompacted *uuid.UUID
		)
		const qRestore = `
			UPDATE sessions
			SET head_message_id            = $3,
			    summary                    = CASE WHEN $4::boolean THEN $5::text ELSE summary END,
			    compacted_up_to_message_id = CASE WHEN $4::boolean THEN $6::uuid ELSE compacted_up_to_message_id END
			WHERE id = $1 AND workspace_id = $2
			RETURNING head_message_id, summary, compacted_up_to_message_id`
		if err := tx.QueryRow(
			ctx, qRestore,
			sessionID, *scope.WorkspaceID, cpMsgID,
			shouldRestoreSummary, cpSummarySnap, cpCompactedSnap,
		).Scan(&newHead, &newSummary, &newCompacted); err != nil {
			return err
		}

		resp = &hubv1.RestoreCheckpointResponse{
			RestoredCheckpoint:             cp,
			NewHeadMessageId:               uuidPtrStr(newHead),
			RestoredSummary:                derefStr(newSummary),
			RestoredCompactedUpToMessageId: uuidPtrStr(newCompacted),
			SummaryRestored:                shouldRestoreSummary,
		}

		if idemKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "restore checkpoint")
	}

	_, _ = s.broker.PublishSessionStatus(sessionID.String(), &hubv1.SessionStatusEvent{
		PreviousStatus: dbSessionStatusToProto(currentStatus),
		NewStatus:      dbSessionStatusToProto(currentStatus),
		Reason:         "checkpoint_restored",
		HeadMessageId:  resp.NewHeadMessageId,
	})
	return connect.NewResponse(resp), nil
}

func (s *Server) requireWriteWorkspaceScope(ctx context.Context, bodyWS string) (db.Scope, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok || (scope.UserID == nil && scope.DeviceID == nil) {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated scope required"))
	}

	var reqWS *uuid.UUID
	if trimmed := strings.TrimSpace(bodyWS); trimmed != "" {
		parsed, err := uuid.Parse(trimmed)
		if err != nil || parsed == uuid.Nil {
			return db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		reqWS = &parsed
	}
	if scope.WorkspaceID != nil && reqWS != nil && *scope.WorkspaceID != *reqWS {
		return db.Scope{}, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	if scope.WorkspaceID == nil {
		if reqWS == nil {
			return db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id (or X-Workspace-Id) is required"))
		}
		scope.WorkspaceID = reqWS
	}
	return scope, nil
}

func (s *Server) authenticateHTTPRequest(r *http.Request) (db.Scope, error) {
	if scope, ok := s.scopeExtractor(r.Context()); ok && (scope.UserID != nil || scope.DeviceID != nil) {
		return scope, nil
	}
	if s.httpAuth != nil {
		return s.httpAuth(r)
	}
	return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
}

// claimIdempotency delegates to the shared idempotency layer so that a
// concurrent duplicate (same workspace + key) never executes twice: the winner
// claims the row, in-progress losers get CodeAborted, completed losers replay
// the stored payload, and mismatched fingerprints get CodeAlreadyExists.
func (s *Server) claimIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	operation string,
	requestHash string,
) (json.RawMessage, bool, error) {
	payload, replayed, err := idempotency.AcquireHashed(
		ctx, tx, wsID, key, operation, requestHash, s.now(), gatewayIdempotencyTTL,
	)
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(payload), replayed, nil
}

func (s *Server) completeIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	payload []byte,
) error {
	return idempotency.CompletePayload(ctx, tx, wsID, key, payload)
}

type insertCheckpointParams struct {
	ID                             uuid.UUID
	WorkspaceID                    uuid.UUID
	SessionID                      uuid.UUID
	MessageID                      uuid.UUID
	WorktreeID                     *uuid.UUID
	ParentCheckpointID             *uuid.UUID
	Label                          *string
	GitHeadSHA                     *string
	GitTreeSHA                     *string
	GitRefName                     *string
	DiffAttachmentID               *uuid.UUID
	AgentState                     []byte
	GitBranchName                  *string
	GitHeadDetached                bool
	GitStageTreeSHA                *string
	IsSafetySnapshot               bool
	SessionSummarySnapshot         *string
	CompactedUpToMessageIDSnapshot *uuid.UUID
	BundleAttachmentID             *uuid.UUID
}

func insertCheckpointTx(ctx context.Context, tx pgx.Tx, p insertCheckpointParams) (*hubv1.Checkpoint, error) {
	const q = `
		INSERT INTO checkpoints (
			id, workspace_id, session_id, message_id, worktree_id,
			parent_checkpoint_id, label, git_head_sha, git_tree_sha, git_ref_name,
			diff_attachment_id, agent_state, git_branch_name, git_head_detached,
			git_stage_tree_sha, is_safety_snapshot, session_summary_snapshot,
			compacted_up_to_message_id_snapshot, bundle_attachment_id, ref_status
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12::jsonb, $13, $14,
			$15, $16, $17,
			$18, $19, 'active'
		)
		RETURNING
			id, workspace_id, session_id, message_id, worktree_id,
			parent_checkpoint_id, label, git_head_sha, git_tree_sha, git_ref_name,
			diff_attachment_id, agent_state, git_branch_name, git_head_detached,
			git_stage_tree_sha, is_safety_snapshot, session_summary_snapshot,
			compacted_up_to_message_id_snapshot, bundle_attachment_id, ref_status, created_at`

	return scanCheckpointRow(tx.QueryRow(
		ctx, q,
		p.ID, p.WorkspaceID, p.SessionID, p.MessageID, p.WorktreeID,
		p.ParentCheckpointID, p.Label, p.GitHeadSHA, p.GitTreeSHA, p.GitRefName,
		p.DiffAttachmentID, p.AgentState, p.GitBranchName, p.GitHeadDetached,
		p.GitStageTreeSHA, p.IsSafetySnapshot, p.SessionSummarySnapshot,
		p.CompactedUpToMessageIDSnapshot, p.BundleAttachmentID,
	))
}

func getCheckpointTx(ctx context.Context, tx pgx.Tx, cpID, sessID, wsID uuid.UUID) (*hubv1.Checkpoint, uuid.UUID, *string, *uuid.UUID, error) {
	const q = `
		SELECT
			id, workspace_id, session_id, message_id, worktree_id,
			parent_checkpoint_id, label, git_head_sha, git_tree_sha, git_ref_name,
			diff_attachment_id, agent_state, git_branch_name, git_head_detached,
			git_stage_tree_sha, is_safety_snapshot, session_summary_snapshot,
			compacted_up_to_message_id_snapshot, bundle_attachment_id, ref_status, created_at
		FROM checkpoints
		WHERE id = $1 AND session_id = $2 AND workspace_id = $3`
	cp, err := scanCheckpointRow(tx.QueryRow(ctx, q, cpID, sessID, wsID))
	if err != nil {
		return nil, uuid.Nil, nil, nil, err
	}
	msgID, _ := uuid.Parse(cp.MessageId)
	var sumSnap *string
	if cp.SessionSummarySnapshot != "" {
		s := cp.SessionSummarySnapshot
		sumSnap = &s
	}
	var compSnap *uuid.UUID
	if cp.CompactedUpToMessageIdSnapshot != "" {
		c, err := uuid.Parse(cp.CompactedUpToMessageIdSnapshot)
		if err == nil {
			compSnap = &c
		}
	}
	return cp, msgID, sumSnap, compSnap, nil
}

func scanCheckpointRow(row pgx.Row) (*hubv1.Checkpoint, error) {
	var (
		id, wsID, sessID, msgID uuid.UUID
		wtID, parentCPID        *uuid.UUID
		label, headSHA, treeSHA *string
		refName                 *string
		diffAttID               *uuid.UUID
		agentState              []byte
		branchName              *string
		headDetached            bool
		stageTreeSHA            *string
		isSafety                bool
		summarySnap             *string
		compactedSnap           *uuid.UUID
		bundleAttID             *uuid.UUID
		refStatus               string
		createdAt               time.Time
	)
	if err := row.Scan(
		&id, &wsID, &sessID, &msgID, &wtID,
		&parentCPID, &label, &headSHA, &treeSHA, &refName,
		&diffAttID, &agentState, &branchName, &headDetached,
		&stageTreeSHA, &isSafety, &summarySnap,
		&compactedSnap, &bundleAttID, &refStatus, &createdAt,
	); err != nil {
		return nil, err
	}
	return &hubv1.Checkpoint{
		Id:                             id.String(),
		WorkspaceId:                    wsID.String(),
		SessionId:                      sessID.String(),
		MessageId:                      msgID.String(),
		WorktreeId:                     uuidPtrStr(wtID),
		ParentCheckpointId:             uuidPtrStr(parentCPID),
		Label:                          derefStr(label),
		GitHeadSha:                     derefStr(headSHA),
		GitTreeSha:                     derefStr(treeSHA),
		GitRefName:                     derefStr(refName),
		DiffAttachmentId:               uuidPtrStr(diffAttID),
		AgentStateJson:                 string(agentState),
		GitBranchName:                  derefStr(branchName),
		GitHeadDetached:                headDetached,
		GitStageTreeSha:                derefStr(stageTreeSHA),
		IsSafetySnapshot:               isSafety,
		SessionSummarySnapshot:         derefStr(summarySnap),
		CompactedUpToMessageIdSnapshot: uuidPtrStr(compactedSnap),
		BundleAttachmentId:             uuidPtrStr(bundleAttID),
		RefStatus:                      dbCheckpointRefStatusToProto(refStatus),
		CreatedAt:                      timestamppb.New(createdAt),
	}, nil
}

func isMessageAncestorTx(ctx context.Context, tx pgx.Tx, sessionID, leafID, targetID uuid.UUID) (bool, error) {
	const q = `
		WITH RECURSIVE ancestors(id, parent_id, depth) AS (
			SELECT m.id, m.parent_id, 0
			FROM messages m
			WHERE m.id = $1 AND m.session_id = $2
			UNION ALL
			SELECT p.id, p.parent_id, a.depth + 1
			FROM ancestors a
			JOIN messages p ON p.id = a.parent_id AND p.session_id = $2
			WHERE a.depth < 10000
		)
		SELECT EXISTS (SELECT 1 FROM ancestors WHERE id = $3)`
	var exists bool
	if err := tx.QueryRow(ctx, q, leafID, sessionID, targetID).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func mapGatewayDBError(err error, op string) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s: resource not found", op))
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: permission denied by row-level security", op))
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s: conflict (%s)", op, pgErr.ConstraintName))
		case "23503", "23514", "22P02":
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: constraint failed (%s)", op, pgErr.ConstraintName))
		}
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %w", op, err))
}

func writeHTTPAuthError(w http.ResponseWriter, err error) {
	code := connect.CodeOf(err)
	if code == connect.CodePermissionDenied {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Error(w, err.Error(), http.StatusUnauthorized)
}

func writeHTTPDBError(w http.ResponseWriter, err error) {
	mapped := mapGatewayDBError(err, "stream")
	switch connect.CodeOf(mapped) {
	case connect.CodeNotFound:
		http.Error(w, mapped.Error(), http.StatusNotFound)
	case connect.CodePermissionDenied:
		http.Error(w, mapped.Error(), http.StatusForbidden)
	case connect.CodeInvalidArgument:
		http.Error(w, mapped.Error(), http.StatusBadRequest)
	default:
		http.Error(w, mapped.Error(), http.StatusInternalServerError)
	}
}

func parseOptionalUUID(raw, field string) (*uuid.UUID, error) {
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

func nullableStr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func hashStrings(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}

func numericToUSDString(n pgtype.Numeric) (string, error) {
	if !n.Valid {
		return protocol.USDAmount(0).String(), nil
	}
	amt, err := protocol.FromPGNumeric(n)
	if err != nil {
		return "", err
	}
	return amt.String(), nil
}

func terminalStatusToDB(s hubv1.SessionTerminalStatus) (string, error) {
	switch s {
	case hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED:
		return "completed", nil
	case hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_FAILED:
		return "failed", nil
	case hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_ABORTED:
		return "aborted", nil
	default:
		return "", errors.New("terminal_status must be COMPLETED, FAILED, or ABORTED")
	}
}

func serviceTypeToDB(s hubv1.ServiceType) (string, error) {
	switch s {
	case hubv1.ServiceType_SERVICE_TYPE_AGENT_RUNTIME:
		return "agent_runtime", nil
	case hubv1.ServiceType_SERVICE_TYPE_MCP_SERVER:
		return "mcp_server", nil
	case hubv1.ServiceType_SERVICE_TYPE_LOCAL_LLM:
		return "local_llm", nil
	case hubv1.ServiceType_SERVICE_TYPE_SHELL_DAEMON:
		return "shell_daemon", nil
	default:
		return "", errors.New("invalid service_type")
	}
}

func dbServiceTypeToProto(s string) hubv1.ServiceType {
	switch s {
	case "agent_runtime":
		return hubv1.ServiceType_SERVICE_TYPE_AGENT_RUNTIME
	case "mcp_server":
		return hubv1.ServiceType_SERVICE_TYPE_MCP_SERVER
	case "local_llm":
		return hubv1.ServiceType_SERVICE_TYPE_LOCAL_LLM
	case "shell_daemon":
		return hubv1.ServiceType_SERVICE_TYPE_SHELL_DAEMON
	default:
		return hubv1.ServiceType_SERVICE_TYPE_UNSPECIFIED
	}
}

func endpointProtocolToDB(p hubv1.EndpointProtocol) (string, error) {
	switch p {
	case hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_GRPC:
		return "grpc", nil
	case hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_HTTPS:
		return "https", nil
	case hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_HTTP:
		return "http", nil
	case hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_WSS:
		return "wss", nil
	default:
		return "", errors.New("invalid endpoint protocol")
	}
}

func dbEndpointProtocolToProto(p string) hubv1.EndpointProtocol {
	switch p {
	case "grpc":
		return hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_GRPC
	case "https":
		return hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_HTTPS
	case "http":
		return hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_HTTP
	case "wss":
		return hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_WSS
	default:
		return hubv1.EndpointProtocol_ENDPOINT_PROTOCOL_UNSPECIFIED
	}
}

func endpointHealthToDB(h hubv1.EndpointHealthStatus) string {
	switch h {
	case hubv1.EndpointHealthStatus_ENDPOINT_HEALTH_STATUS_HEALTHY:
		return "healthy"
	case hubv1.EndpointHealthStatus_ENDPOINT_HEALTH_STATUS_DEGRADED:
		return "degraded"
	default:
		return "unreachable"
	}
}

func dbEndpointHealthToProto(h string) hubv1.EndpointHealthStatus {
	switch h {
	case "healthy":
		return hubv1.EndpointHealthStatus_ENDPOINT_HEALTH_STATUS_HEALTHY
	case "degraded":
		return hubv1.EndpointHealthStatus_ENDPOINT_HEALTH_STATUS_DEGRADED
	case "unreachable":
		return hubv1.EndpointHealthStatus_ENDPOINT_HEALTH_STATUS_UNREACHABLE
	default:
		return hubv1.EndpointHealthStatus_ENDPOINT_HEALTH_STATUS_UNSPECIFIED
	}
}

func protoBlockTypeToProtocol(bt hubv1.BlockType) (protocol.BlockType, error) {
	switch bt {
	case hubv1.BlockType_BLOCK_TYPE_TEXT:
		return protocol.BlockTypeText, nil
	case hubv1.BlockType_BLOCK_TYPE_THINKING:
		return protocol.BlockTypeThinking, nil
	case hubv1.BlockType_BLOCK_TYPE_TOOL_USE:
		return protocol.BlockTypeToolUse, nil
	case hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
		return protocol.BlockTypeToolResult, nil
	case hubv1.BlockType_BLOCK_TYPE_ATTACHMENT:
		return protocol.BlockTypeAttachment, nil
	default:
		return "", errors.New("invalid block_type")
	}
}

func dbBlockTypeToProto(bt string) hubv1.BlockType {
	switch bt {
	case "text":
		return hubv1.BlockType_BLOCK_TYPE_TEXT
	case "thinking":
		return hubv1.BlockType_BLOCK_TYPE_THINKING
	case "tool_use":
		return hubv1.BlockType_BLOCK_TYPE_TOOL_USE
	case "tool_result":
		return hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT
	case "attachment":
		return hubv1.BlockType_BLOCK_TYPE_ATTACHMENT
	default:
		return hubv1.BlockType_BLOCK_TYPE_UNSPECIFIED
	}
}

func protoMessageRoleToDB(r hubv1.MessageRole) (string, error) {
	switch r {
	case hubv1.MessageRole_MESSAGE_ROLE_SYSTEM:
		return "system", nil
	case hubv1.MessageRole_MESSAGE_ROLE_USER:
		return "user", nil
	case hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT:
		return "assistant", nil
	case hubv1.MessageRole_MESSAGE_ROLE_TOOL:
		return "tool", nil
	default:
		return "", errors.New("invalid message_role")
	}
}

func dbMessageRoleToProto(r string) hubv1.MessageRole {
	switch r {
	case "system":
		return hubv1.MessageRole_MESSAGE_ROLE_SYSTEM
	case "user":
		return hubv1.MessageRole_MESSAGE_ROLE_USER
	case "assistant":
		return hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT
	case "tool":
		return hubv1.MessageRole_MESSAGE_ROLE_TOOL
	default:
		return hubv1.MessageRole_MESSAGE_ROLE_UNSPECIFIED
	}
}

func protoMessageStatusToDB(s hubv1.MessageStatus) (string, error) {
	switch s {
	case hubv1.MessageStatus_MESSAGE_STATUS_STREAMING:
		return "streaming", nil
	case hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED:
		return "completed", nil
	case hubv1.MessageStatus_MESSAGE_STATUS_FAILED:
		return "failed", nil
	case hubv1.MessageStatus_MESSAGE_STATUS_ABORTED:
		return "aborted", nil
	default:
		return "", errors.New("invalid message_status")
	}
}

func dbMessageStatusToProto(s string) hubv1.MessageStatus {
	switch s {
	case "streaming":
		return hubv1.MessageStatus_MESSAGE_STATUS_STREAMING
	case "completed":
		return hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED
	case "failed":
		return hubv1.MessageStatus_MESSAGE_STATUS_FAILED
	case "aborted":
		return hubv1.MessageStatus_MESSAGE_STATUS_ABORTED
	default:
		return hubv1.MessageStatus_MESSAGE_STATUS_UNSPECIFIED
	}
}

func dbSessionStatusToProto(s string) hubv1.SessionStatus {
	switch s {
	case "queued":
		return hubv1.SessionStatus_SESSION_STATUS_QUEUED
	case "active":
		return hubv1.SessionStatus_SESSION_STATUS_ACTIVE
	case "waiting_approval":
		return hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL
	case "waiting_input":
		return hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT
	case "paused":
		return hubv1.SessionStatus_SESSION_STATUS_PAUSED
	case "completed":
		return hubv1.SessionStatus_SESSION_STATUS_COMPLETED
	case "failed":
		return hubv1.SessionStatus_SESSION_STATUS_FAILED
	case "aborted":
		return hubv1.SessionStatus_SESSION_STATUS_ABORTED
	case "archived":
		return hubv1.SessionStatus_SESSION_STATUS_ARCHIVED
	default:
		return hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED
	}
}

func dbCheckpointRefStatusToProto(s string) hubv1.CheckpointRefStatus {
	switch s {
	case "active":
		return hubv1.CheckpointRefStatus_CHECKPOINT_REF_STATUS_ACTIVE
	case "pending_prune":
		return hubv1.CheckpointRefStatus_CHECKPOINT_REF_STATUS_PENDING_PRUNE
	case "pruned":
		return hubv1.CheckpointRefStatus_CHECKPOINT_REF_STATUS_PRUNED
	default:
		return hubv1.CheckpointRefStatus_CHECKPOINT_REF_STATUS_UNSPECIFIED
	}
}
