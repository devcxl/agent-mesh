package approval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultApprovalTTL    = 15 * time.Minute
	maxApprovalTTL        = 7 * 24 * time.Hour
	defaultPageSize       = 50
	maxPageSize           = 200
	maxToolNameLen        = 128
	maxTreeSHALen         = 64
	maxApprovalBatchItems = 200
)

var (
	// ErrNilPool indicates NewService was called without a *pgxpool.Pool (or Store).
	ErrNilPool = errors.New("approval: database pool must not be nil")
)

// BatchWakeupEvent is emitted when the last pending approval in a batch transitions to a resolved state.
type BatchWakeupEvent struct {
	WorkspaceID     uuid.UUID
	SessionID       uuid.UUID
	TaskID          *uuid.UUID
	ApprovalBatchID uuid.UUID
	CheckpointID    *uuid.UUID
	ExpectedTreeSHA string
	FencingToken    *int64
	Approvals       []*hubv1.ToolApproval
	ResolvedAt      time.Time
}

// ApprovalBatchEvent describes a newly persisted approval batch that must be
// pushed to the session SSE stream as ApprovalRequired + WAITING_APPROVAL.
type ApprovalBatchEvent struct {
	WorkspaceID     uuid.UUID
	SessionID       uuid.UUID
	TaskID          *uuid.UUID
	ApprovalBatchID uuid.UUID
	CheckpointID    *uuid.UUID
	ExpectedTreeSHA string
	FencingToken    int64
	Approvals       []*hubv1.ToolApproval
}

// LifecyclePublisher fans approval lifecycle changes out to session SSE topics.
// It is optional; when nil the service still persists everything.
type LifecyclePublisher interface {
	PublishApprovalBatch(ctx context.Context, event ApprovalBatchEvent) error
	PublishSessionStatus(ctx context.Context, workspaceID, sessionID uuid.UUID, previousStatus, status, reason string) error
}

// BatchWakeupPublisher receives wakeup events when all items in an approval batch are resolved.
type BatchWakeupPublisher interface {
	PublishBatchWakeup(ctx context.Context, event BatchWakeupEvent) error
}

// BatchWakeupPublisherFunc adapts a function into a BatchWakeupPublisher.
type BatchWakeupPublisherFunc func(ctx context.Context, event BatchWakeupEvent) error

// PublishBatchWakeup calls f(ctx, event).
func (f BatchWakeupPublisherFunc) PublishBatchWakeup(ctx context.Context, event BatchWakeupEvent) error {
	return f(ctx, event)
}

// ScopeExtractor retrieves the authenticated db.Scope from ctx.
type ScopeExtractor = auth.ScopeExtractor

// CreateBatchItem holds a validated, redacted approval item ready for persistence.
type CreateBatchItem struct {
	ID                uuid.UUID
	MessageBlockID    uuid.UUID
	ToolID            *uuid.UUID
	ToolName          string
	ArgumentsSnapshot []byte
	RiskReason        *string
}

// CreateBatchParams holds parameters for Store.CreateApprovalBatch.
type CreateBatchParams struct {
	Scope                         db.Scope
	WorkspaceID                   uuid.UUID
	SessionID                     uuid.UUID
	CheckpointID                  *uuid.UUID
	ExpectedGitTreeSHA            *string
	ExpectedFencingToken          int64
	ExecutionClaimProtocolVersion int32
	ApprovalBatchID               uuid.UUID
	RequestedByUserID             *uuid.UUID
	RequestedByDeviceID           *uuid.UUID
	ExpiresAt                     time.Time
	Items                         []CreateBatchItem
	IdempotencyKey                string
	RequestHash                   string
}

// CreateBatchResult is returned by Store.CreateApprovalBatch.
type CreateBatchResult struct {
	Response      *hubv1.CreateApprovalBatchResponse
	SessionTaskID *uuid.UUID
	Replayed      bool
}

// ListPendingParams holds parameters for Store.ListPendingApprovals.
type ListPendingParams struct {
	Scope           db.Scope
	WorkspaceID     *uuid.UUID
	SessionID       *uuid.UUID
	CursorCreatedAt *time.Time
	CursorID        *uuid.UUID
	PageSize        int
}

// ListPendingResult is returned by Store.ListPendingApprovals.
type ListPendingResult struct {
	Approvals     []*hubv1.ToolApproval
	NextPageToken string
}

// GetApprovalParams holds parameters for Store.GetApproval.
type GetApprovalParams struct {
	Scope       db.Scope
	WorkspaceID uuid.UUID
	ApprovalID  uuid.UUID
}

// GetApprovalResult is returned by Store.GetApproval.
type GetApprovalResult struct {
	Approval          *hubv1.ToolApproval
	BatchPendingCount int32
	BatchTotalCount   int32
}

// ListSessionApprovalsParams holds parameters for Store.ListSessionApprovals.
type ListSessionApprovalsParams struct {
	Scope           db.Scope
	WorkspaceID     uuid.UUID
	SessionID       uuid.UUID
	BatchID         *uuid.UUID
	PageSize        int
	CursorCreatedAt *time.Time
	CursorID        *uuid.UUID
}

// ListSessionApprovalsResult is returned by Store.ListSessionApprovals.
type ListSessionApprovalsResult struct {
	Approvals      []*hubv1.ToolApproval
	ExecutionFence int64
	SessionStatus  string
	NextPageToken  string
}

// ResolveParams holds parameters for Store.ResolveApproval.
type ResolveParams struct {
	Scope             db.Scope
	WorkspaceID       uuid.UUID
	ApprovalID        uuid.UUID
	Decision          hubv1.ApprovalDecision
	TargetStatus      string
	ModifiedArgsJSON  []byte
	DecisionNote      *string
	DecidedByUserID   *uuid.UUID
	DecidedByDeviceID *uuid.UUID
	IdempotencyKey    string
	RequestHash       string
}

// ResolveResult is returned by Store.ResolveApproval.
type ResolveResult struct {
	Response    *hubv1.ResolveApprovalResponse
	WakeupEvent *BatchWakeupEvent
	Replayed    bool
}

// ExpiredApprovalSession is a session moved out of waiting_approval because it
// no longer has any pending (unexpired) approvals.
type ExpiredApprovalSession struct {
	WorkspaceID uuid.UUID
	SessionID   uuid.UUID
	TaskID      *uuid.UUID
}

// Store abstracts approval persistence (defaulting to PostgreSQL RLS via Pool).
type Store interface {
	CreateApprovalBatch(ctx context.Context, params CreateBatchParams) (*CreateBatchResult, error)
	ListPendingApprovals(ctx context.Context, params ListPendingParams) (*ListPendingResult, error)
	GetApproval(ctx context.Context, params GetApprovalParams) (*GetApprovalResult, error)
	ListSessionApprovals(ctx context.Context, params ListSessionApprovalsParams) (*ListSessionApprovalsResult, error)
	ResolveApproval(ctx context.Context, params ResolveParams) (*ResolveResult, error)
	ReconcileExpiredApprovals(ctx context.Context, limit int32) ([]ExpiredApprovalSession, error)
}

// Metrics receives approval latency and pending-depth signals. Implementations
// must be cheap and non-blocking; nil disables recording.
type Metrics interface {
	RecordApprovalLatency(ctx context.Context, decision string, seconds float64)
	RecordApprovalPending(ctx context.Context, pending int64)
}

// ServiceConfig configures the approval service.
type ServiceConfig struct {
	Pool            *pgxpool.Pool
	Store           Store // Optional override for unit tests; defaults to PostgreSQL RLS store using Pool.
	Notifier        notification.NotificationDispatcher
	WakeupPublisher BatchWakeupPublisher
	Lifecycle       LifecyclePublisher
	ScopeExtractor  ScopeExtractor
	Metrics         Metrics
	Now             func() time.Time
	DefaultTTL      time.Duration
	IdempotencyTTL  time.Duration
}

// Service implements hubv1connect.ApprovalServiceHandler.
type Service struct {
	store          Store
	notifier       notification.NotificationDispatcher
	wakeup         BatchWakeupPublisher
	lifecycle      LifecyclePublisher
	scopeExtractor ScopeExtractor
	metrics        Metrics
	now            func() time.Time
	defaultTTL     time.Duration
	idempotencyTTL time.Duration
}

var _ hubv1connect.ApprovalServiceHandler = (*Service)(nil)

// NewService constructs an approval Service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Pool == nil && cfg.Store == nil {
		return nil, ErrNilPool
	}
	extractor := cfg.ScopeExtractor
	if extractor == nil {
		extractor = auth.ScopeFromContext
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	defTTL := cfg.DefaultTTL
	if defTTL <= 0 {
		defTTL = defaultApprovalTTL
	}
	idemTTL := cfg.IdempotencyTTL
	if idemTTL <= 0 {
		idemTTL = idempotency.DefaultTTL
	}
	store := cfg.Store
	if store == nil {
		store = &pgxStore{
			pool:           cfg.Pool,
			now:            nowFn,
			idempotencyTTL: idemTTL,
		}
	}
	return &Service{
		store:          store,
		notifier:       cfg.Notifier,
		wakeup:         cfg.WakeupPublisher,
		lifecycle:      cfg.Lifecycle,
		scopeExtractor: extractor,
		metrics:        cfg.Metrics,
		now:            nowFn,
		defaultTTL:     defTTL,
		idempotencyTTL: idemTTL,
	}, nil
}

// ============================================================================
// hub.v1.ApprovalService
// ============================================================================

// CreateApprovalBatch freezes checkpoint/tree/fencing state onto a batch of tool_approvals,
// redacts arguments via protocol.DefaultRedactor.RedactJSON, and triggers async notification dispatch.
func (s *Service) CreateApprovalBatch(
	ctx context.Context,
	req *connect.Request[hubv1.CreateApprovalBatchRequest],
) (*connect.Response[hubv1.CreateApprovalBatchResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	reqUserID, reqDeviceID := actorIDsFromContext(ctx, scope)

	sessionID, err := connectx.ParseNonNilUUID(msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	checkpointRaw := strings.TrimSpace(msg.GetCheckpointId())
	if checkpointRaw == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint_id is required for an approval batch"))
	}
	cid, err := connectx.ParseNonNilUUID(checkpointRaw, "checkpoint_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	checkpointID := &cid

	treeSHA := strings.TrimSpace(msg.GetExpectedGitTreeSha())
	if treeSHA == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expected_git_tree_sha is required for an approval batch"))
	}
	if len(treeSHA) > maxTreeSHALen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("expected_git_tree_sha exceeds %d characters", maxTreeSHALen))
	}
	treeSHAPtr := &treeSHA

	if msg.GetExpectedFencingToken() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expected_fencing_token must be non-negative"))
	}
	fencingToken := msg.GetExpectedFencingToken()

	claimProtocolVersion := msg.GetExecutionClaimProtocolVersion()
	if claimProtocolVersion != 0 && claimProtocolVersion != ExecutionClaimProtocolVersion {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("execution_claim_protocol_version %d is not supported", claimProtocolVersion))
	}
	if claimProtocolVersion == ExecutionClaimProtocolVersion && (scope.DeviceID == nil || *scope.DeviceID == uuid.Nil) {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("execution claim protocol requires an authenticated executing device"))
	}

	var batchID uuid.UUID
	if strings.TrimSpace(msg.GetApprovalBatchId()) != "" {
		batchID, err = connectx.ParseNonNilUUID(msg.GetApprovalBatchId(), "approval_batch_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	} else {
		batchID = connectx.NewUUIDv7()
	}

	if len(msg.GetItems()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("items must not be empty"))
	}
	if len(msg.GetItems()) > maxApprovalBatchItems {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("items must contain at most %d entries", maxApprovalBatchItems))
	}
	if err := idempotency.ValidateKey(msg.GetIdempotencyKey()); err != nil {
		return nil, err
	}

	ttl := s.defaultTTL
	if msg.GetTtlSeconds() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("ttl_seconds must be non-negative"))
	}
	if msg.GetTtlSeconds() > 0 {
		ttl = time.Duration(msg.GetTtlSeconds()) * time.Second
		if ttl > maxApprovalTTL {
			ttl = maxApprovalTTL
		}
	}
	expiresAt := s.now().UTC().Add(ttl)

	prepared := make([]CreateBatchItem, 0, len(msg.GetItems()))
	for i, item := range msg.GetItems() {
		if item == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("items[%d] must not be nil", i))
		}
		blkID, err := connectx.ParseNonNilUUID(item.GetMessageBlockId(), fmt.Sprintf("items[%d].message_block_id", i))
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		var toolID *uuid.UUID
		if strings.TrimSpace(item.GetToolId()) != "" {
			tid, err := connectx.ParseNonNilUUID(item.GetToolId(), fmt.Sprintf("items[%d].tool_id", i))
			if err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, err)
			}
			toolID = &tid
		}
		toolName := strings.TrimSpace(item.GetToolName())
		if toolName == "" || len(toolName) > maxToolNameLen {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("items[%d].tool_name must be 1..%d characters", i, maxToolNameLen))
		}
		rawArgs := strings.TrimSpace(item.GetArgumentsSnapshotJson())
		if rawArgs == "" {
			rawArgs = "{}"
		}
		if !json.Valid([]byte(rawArgs)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("items[%d].arguments_snapshot_json must be valid JSON", i))
		}
		// 3-Exit Redaction before PostgreSQL persistence.
		redactedArgs, _ := protocol.DefaultRedactor.RedactJSON([]byte(rawArgs))

		var riskReason *string
		if rr := strings.TrimSpace(item.GetRiskReason()); rr != "" {
			redactedRR, _ := protocol.DefaultRedactor.RedactText(rr)
			riskReason = &redactedRR
		}

		prepared = append(prepared, CreateBatchItem{
			ID:                connectx.NewUUIDv7(),
			MessageBlockID:    blkID,
			ToolID:            toolID,
			ToolName:          toolName,
			ArgumentsSnapshot: redactedArgs,
			RiskReason:        riskReason,
		})
	}

	// The fingerprint covers only client-supplied fields: batch_id is generated
	// when omitted, so hashing the generated value would make an identical retry
	// look like a different request.
	reqHashParts := []string{
		"CreateApprovalBatch",
		wsID.String(),
		sessionID.String(),
		connectx.UUIDPtrString(checkpointID),
		treeSHA,
		strconv.FormatInt(fencingToken, 10),
		strings.TrimSpace(msg.GetApprovalBatchId()),
		strconv.FormatInt(int64(msg.GetTtlSeconds()), 10),
		strconv.FormatInt(int64(claimProtocolVersion), 10),
	}
	for _, it := range prepared {
		rr := ""
		if it.RiskReason != nil {
			rr = *it.RiskReason
		}
		reqHashParts = append(reqHashParts, it.MessageBlockID.String(), connectx.UUIDPtrString(it.ToolID), it.ToolName, string(it.ArgumentsSnapshot), rr)
	}
	reqHash := connectx.HashStrings(reqHashParts...)

	res, err := s.store.CreateApprovalBatch(ctx, CreateBatchParams{
		Scope:                         scope,
		WorkspaceID:                   wsID,
		SessionID:                     sessionID,
		CheckpointID:                  checkpointID,
		ExpectedGitTreeSHA:            treeSHAPtr,
		ExpectedFencingToken:          fencingToken,
		ExecutionClaimProtocolVersion: claimProtocolVersion,
		ApprovalBatchID:               batchID,
		RequestedByUserID:             reqUserID,
		RequestedByDeviceID:           reqDeviceID,
		ExpiresAt:                     expiresAt,
		Items:                         prepared,
		IdempotencyKey:                msg.GetIdempotencyKey(),
		RequestHash:                   reqHash,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	if !res.Replayed && s.lifecycle != nil && len(res.Response.GetApprovals()) > 0 {
		publishedBatchID := batchID
		if parsed, err := uuid.Parse(res.Response.GetApprovalBatchId()); err == nil {
			publishedBatchID = parsed
		}
		// Publish only for the fresh transition: replaying an old create request
		// must not push WAITING_APPROVAL back onto an already-resolved session.
		_ = s.lifecycle.PublishApprovalBatch(ctx, ApprovalBatchEvent{
			WorkspaceID:     wsID,
			SessionID:       sessionID,
			TaskID:          res.SessionTaskID,
			ApprovalBatchID: publishedBatchID,
			CheckpointID:    checkpointID,
			ExpectedTreeSHA: treeSHA,
			FencingToken:    fencingToken,
			Approvals:       res.Response.GetApprovals(),
		})
	}

	if !res.Replayed && s.notifier != nil && len(res.Response.GetApprovals()) > 0 {
		approvalIDs := make([]uuid.UUID, 0, len(res.Response.Approvals))
		toolNames := make([]string, 0, len(res.Response.Approvals))
		for _, a := range res.Response.Approvals {
			if parsedID, err := uuid.Parse(a.GetId()); err == nil {
				approvalIDs = append(approvalIDs, parsedID)
			}
			toolNames = append(toolNames, a.GetToolName())
		}
		if len(approvalIDs) > 0 {
			summary := fmt.Sprintf("%d tool approval(s) required: %s", len(toolNames), strings.Join(toolNames, ", "))
			redactedSummary, _ := protocol.DefaultRedactor.RedactText(summary)
			deepLink := notification.BuildApprovalDeepLink(wsID, res.SessionTaskID, sessionID, approvalIDs[0])
			s.notifier.DispatchApprovalBatchAsync(ctx, notification.ApprovalNotification{
				WorkspaceID:     wsID,
				TaskID:          res.SessionTaskID,
				SessionID:       sessionID,
				ApprovalBatchID: batchID,
				ApprovalIDs:     approvalIDs,
				Title:           "Approval Required",
				Summary:         redactedSummary,
				DeepLink:        deepLink,
				CreatedAt:       s.now().UTC(),
			})
		}
	}

	if s.metrics != nil {
		s.metrics.RecordApprovalPending(ctx, int64(len(res.Response.GetApprovals())))
	}
	return connect.NewResponse(res.Response), nil
}

// ListPendingApprovals lists pending non-expired approvals.
// When workspace_id is omitted, uses db.WithScopeReadOnlyTx with UserID set and WorkspaceID == nil
// to aggregate cross-workspace approvals strictly across member workspaces (rejects device-only callers).
func (s *Service) ListPendingApprovals(
	ctx context.Context,
	req *connect.Request[hubv1.ListPendingApprovalsRequest],
) (*connect.Response[hubv1.ListPendingApprovalsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil && scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated principal"))
	}

	var reqWS *uuid.UUID
	if msg.WorkspaceId != nil && strings.TrimSpace(*msg.WorkspaceId) != "" {
		parsed, err := connectx.ParseNonNilUUID(*msg.WorkspaceId, "workspace_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		reqWS = &parsed
	}

	if scope.WorkspaceID != nil && reqWS != nil && *scope.WorkspaceID != *reqWS {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}

	effectiveScope := scope
	var filterWS *uuid.UUID
	if reqWS != nil {
		effectiveScope.WorkspaceID = reqWS
		filterWS = reqWS
	} else if scope.WorkspaceID != nil {
		filterWS = scope.WorkspaceID
	} else {
		// Cross-workspace inbox aggregation: strictly user-only; reject device-only callers.
		if effectiveScope.UserID == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required for device callers"))
		}
		effectiveScope.WorkspaceID = nil
	}

	var filterSess *uuid.UUID
	if msg.SessionId != nil && strings.TrimSpace(*msg.SessionId) != "" {
		parsed, err := connectx.ParseNonNilUUID(*msg.SessionId, "session_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		filterSess = &parsed
	}

	pageSize := int(msg.GetPageSize())
	if pageSize < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must be non-negative"))
	}
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	var cursorCreatedAt *time.Time
	var cursorID *uuid.UUID
	if tok := strings.TrimSpace(msg.GetPageToken()); tok != "" {
		ts, id, err := connectx.DecodePageCursor(tok)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		cursorCreatedAt = &ts
		cursorID = &id
	}

	res, err := s.store.ListPendingApprovals(ctx, ListPendingParams{
		Scope:           effectiveScope,
		WorkspaceID:     filterWS,
		SessionID:       filterSess,
		CursorCreatedAt: cursorCreatedAt,
		CursorID:        cursorID,
		PageSize:        pageSize,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	if s.metrics != nil {
		s.metrics.RecordApprovalPending(ctx, int64(len(res.Approvals)))
	}
	return connect.NewResponse(&hubv1.ListPendingApprovalsResponse{
		Approvals:     res.Approvals,
		NextPageToken: res.NextPageToken,
	}), nil
}

// GetApproval returns one approval (any status) scoped to a workspace, plus
// batch pending/total counts so callers can wait on a resolution without polling
// the pending-only inbox.
func (s *Service) GetApproval(
	ctx context.Context,
	req *connect.Request[hubv1.GetApprovalRequest],
) (*connect.Response[hubv1.GetApprovalResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	approvalID, err := connectx.ParseNonNilUUID(msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	res, err := s.store.GetApproval(ctx, GetApprovalParams{
		Scope:       scope,
		WorkspaceID: wsID,
		ApprovalID:  approvalID,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}
	return connect.NewResponse(&hubv1.GetApprovalResponse{
		Approval:          res.Approval,
		BatchPendingCount: res.BatchPendingCount,
		BatchTotalCount:   res.BatchTotalCount,
	}), nil
}

// ListSessionApprovals returns one session's approvals regardless of status.
// It is the restart-continuity read path: a node that restarted during
// waiting_approval reconstructs the durable batch even if the user decision
// landed while no node process was running. It is deliberately a device-only
// recovery projection: ordinary workspace readers (users/viewers/read_only
// devices) must use GetApproval/ListPendingApprovals and never receive the live
// execution epoch or a session's full approval history.
func (s *Service) ListSessionApprovals(
	ctx context.Context,
	req *connect.Request[hubv1.ListSessionApprovalsRequest],
) (*connect.Response[hubv1.ListSessionApprovalsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("ListSessionApprovals requires an authenticated executing device"))
	}
	sessionID, err := connectx.ParseNonNilUUID(msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var batchID *uuid.UUID
	if msg.ApprovalBatchId != nil && strings.TrimSpace(*msg.ApprovalBatchId) != "" {
		parsed, err := connectx.ParseNonNilUUID(*msg.ApprovalBatchId, "approval_batch_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		batchID = &parsed
	}

	pageSize := int(msg.GetPageSize())
	if pageSize <= 0 {
		pageSize = maxPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	var cursorCreatedAt *time.Time
	var cursorID *uuid.UUID
	if token := strings.TrimSpace(msg.GetPageToken()); token != "" {
		createdAt, id, err := connectx.DecodePageCursor(token)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		cursorCreatedAt = &createdAt
		cursorID = &id
	}

	res, err := s.store.ListSessionApprovals(ctx, ListSessionApprovalsParams{
		Scope:           scope,
		WorkspaceID:     wsID,
		SessionID:       sessionID,
		BatchID:         batchID,
		PageSize:        pageSize,
		CursorCreatedAt: cursorCreatedAt,
		CursorID:        cursorID,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}
	return connect.NewResponse(&hubv1.ListSessionApprovalsResponse{
		Approvals:                    res.Approvals,
		SessionExecutionFencingToken: res.ExecutionFence,
		SessionStatus:                res.SessionStatus,
		NextPageToken:                res.NextPageToken,
	}), nil
}

// ResolveApproval performs an idempotent CAS state transition on a pending approval,
// re-validates modified arguments against tools.input_schema and hard policy constraints,
// and emits a BatchWakeupEvent ONLY when remaining pending count in (session_id, approval_batch_id) reaches 0.
func (s *Service) ResolveApproval(
	ctx context.Context,
	req *connect.Request[hubv1.ResolveApprovalRequest],
) (*connect.Response[hubv1.ResolveApprovalResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if err := ensureApprovalDecisionUser(ctx, scope); err != nil {
		return nil, err
	}
	decidedByUserID, decidedByDeviceID := actorIDsFromContext(ctx, scope)

	approvalID, err := connectx.ParseNonNilUUID(msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	targetStatus, err := decisionToDBStatus(msg.GetDecision())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := idempotency.ValidateKey(msg.GetIdempotencyKey()); err != nil {
		return nil, err
	}

	var modifiedArgsJSON []byte
	if msg.GetDecision() == hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED {
		rawMod := strings.TrimSpace(msg.GetModifiedArgumentsJson())
		if rawMod == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("modified_arguments_json is required for MODIFIED_APPROVED"))
		}
		if !json.Valid([]byte(rawMod)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("modified_arguments_json must be valid JSON"))
		}
		modifiedArgsJSON, _ = protocol.DefaultRedactor.RedactJSON([]byte(rawMod))
	}

	var decisionNote *string
	if note := strings.TrimSpace(msg.GetDecisionNote()); note != "" {
		redactedNote, _ := protocol.DefaultRedactor.RedactText(note)
		decisionNote = &redactedNote
	}

	noteStr := ""
	if decisionNote != nil {
		noteStr = *decisionNote
	}
	reqHash := connectx.HashStrings(
		"ResolveApproval",
		wsID.String(),
		approvalID.String(),
		targetStatus,
		string(modifiedArgsJSON),
		noteStr,
	)

	res, err := s.store.ResolveApproval(ctx, ResolveParams{
		Scope:             scope,
		WorkspaceID:       wsID,
		ApprovalID:        approvalID,
		Decision:          msg.GetDecision(),
		TargetStatus:      targetStatus,
		ModifiedArgsJSON:  modifiedArgsJSON,
		DecisionNote:      decisionNote,
		DecidedByUserID:   decidedByUserID,
		DecidedByDeviceID: decidedByDeviceID,
		IdempotencyKey:    msg.GetIdempotencyKey(),
		RequestHash:       reqHash,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	if res.WakeupEvent != nil && s.wakeup != nil {
		// Publish on replays too: the event is reconstructed from durable rows, so
		// a retried request heals a wakeup that was lost after the original commit.
		if err := s.wakeup.PublishBatchWakeup(ctx, *res.WakeupEvent); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("publish batch wakeup: %w", err))
		}
	}

	if s.metrics != nil {
		s.metrics.RecordApprovalPending(ctx, int64(res.Response.GetRemainingPendingInBatch()))
		if !res.Replayed {
			if approval := res.Response.GetApproval(); approval != nil &&
				approval.GetCreatedAt() != nil && approval.GetDecidedAt() != nil {
				latency := approval.GetDecidedAt().AsTime().Sub(approval.GetCreatedAt().AsTime()).Seconds()
				s.metrics.RecordApprovalLatency(ctx, approvalDecisionLabel(targetStatus), latency)
			}
		}
	}

	return connect.NewResponse(res.Response), nil
}

// ReconcileExpiredApprovals expires stale pending approvals and advances any
// session left in waiting_approval with no pending approvals back to active.
// It runs from the Hub reaper so an expired approval never strands a session.
func (s *Service) ReconcileExpiredApprovals(ctx context.Context, limit int32) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	advanced, err := s.store.ReconcileExpiredApprovals(ctx, limit)
	if err != nil {
		return 0, err
	}
	if s.lifecycle == nil {
		return len(advanced), nil
	}
	var publishErrs []error
	for _, sess := range advanced {
		if err := s.lifecycle.PublishSessionStatus(ctx, sess.WorkspaceID, sess.SessionID, "waiting_approval", "active", "approval_expired"); err != nil {
			publishErrs = append(publishErrs,
				fmt.Errorf("publish session %s status after approval expiry: %w", sess.SessionID, err))
		}
	}
	// The approval/session transition is already committed, so a publisher
	// failure cannot be rolled back here. Surface every lost status event
	// instead of silently swallowing it so the reaper/operator can observe and
	// repair it.
	return len(advanced), errors.Join(publishErrs...)
}
