package approval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultApprovalTTL    = 15 * time.Minute
	maxApprovalTTL        = 7 * 24 * time.Hour
	defaultPageSize       = 50
	maxPageSize           = 200
	defaultIdempotencyTTL = 24 * time.Hour
	maxIdempotencyKeyLen  = 160
	maxToolNameLen        = 128
	maxChannelNameLen     = 128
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

// ChannelVault abstracts Vault secret encryption & decryption for notification channels.
type ChannelVault interface {
	EncryptAndStore(ctx context.Context, scope db.Scope, input vault.CreateSecretInput) (*vault.SecretMetadata, error)
	EncryptAndStoreSystem(ctx context.Context, input vault.CreateSecretInput) (*vault.SecretMetadata, error)
	DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error)
}

// ScopeExtractor retrieves the authenticated db.Scope from ctx.
type ScopeExtractor func(ctx context.Context) (db.Scope, bool)

type scopeCtxKey struct{}

// WithScope attaches a db.Scope to ctx for ApprovalService and NotificationChannelService handlers/tests.
func WithScope(ctx context.Context, scope db.Scope) context.Context {
	return context.WithValue(ctx, scopeCtxKey{}, scope)
}

// ScopeFromContext extracts a db.Scope attached via WithScope.
func ScopeFromContext(ctx context.Context) (db.Scope, bool) {
	scope, ok := ctx.Value(scopeCtxKey{}).(db.Scope)
	return scope, ok
}

func defaultScopeExtractor(ctx context.Context) (db.Scope, bool) {
	if s, ok := ScopeFromContext(ctx); ok {
		return s, true
	}
	return auth.ScopeFromContext(ctx)
}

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

// CreateChannelParams holds parameters for Store.CreateNotificationChannel.
type CreateChannelParams struct {
	ChannelID       uuid.UUID
	UserID          uuid.UUID
	WorkspaceID     *uuid.UUID
	DeviceID        *uuid.UUID
	ChannelTypeDB   string
	Name            string
	ConfigJSON      []byte
	SecretID        *uuid.UUID
	SecretPlaintext string
	IsEnabled       bool
	IdempotencyKey  string
	RequestHash     string
}

// ExpiredApprovalSession is a session moved out of waiting_approval because it
// no longer has any pending (unexpired) approvals.
type ExpiredApprovalSession struct {
	WorkspaceID uuid.UUID
	SessionID   uuid.UUID
	TaskID      *uuid.UUID
}

// Store abstracts persistence for approvals and notification channels (defaulting to PostgreSQL RLS via Pool).
type Store interface {
	CreateApprovalBatch(ctx context.Context, params CreateBatchParams) (*CreateBatchResult, error)
	ListPendingApprovals(ctx context.Context, params ListPendingParams) (*ListPendingResult, error)
	GetApproval(ctx context.Context, params GetApprovalParams) (*GetApprovalResult, error)
	ListSessionApprovals(ctx context.Context, params ListSessionApprovalsParams) (*ListSessionApprovalsResult, error)
	ResolveApproval(ctx context.Context, params ResolveParams) (*ResolveResult, error)
	CreateNotificationChannel(ctx context.Context, params CreateChannelParams, v ChannelVault) (*ChannelRecord, bool, error)
	ListNotificationChannels(ctx context.Context, userID uuid.UUID, filterWS *uuid.UUID) ([]ChannelRecord, error)
	DeleteNotificationChannel(ctx context.Context, userID uuid.UUID, scopeWS *uuid.UUID, channelID uuid.UUID) (bool, error)
	GetNotificationChannel(ctx context.Context, scope db.Scope, channelID uuid.UUID) (*ChannelRecord, error)
	ReconcileExpiredApprovals(ctx context.Context, limit int32) ([]ExpiredApprovalSession, error)
}

// Metrics receives approval latency and pending-depth signals. Implementations
// must be cheap and non-blocking; nil disables recording.
type Metrics interface {
	RecordApprovalLatency(ctx context.Context, decision string, seconds float64)
	RecordApprovalPending(ctx context.Context, pending int64)
}

// ServiceConfig configures the approval and notification channel service.
type ServiceConfig struct {
	Pool            *pgxpool.Pool
	Store           Store // Optional override for unit tests; defaults to PostgreSQL RLS store using Pool.
	Vault           ChannelVault
	Notifier        NotificationDispatcher
	WakeupPublisher BatchWakeupPublisher
	Lifecycle       LifecyclePublisher
	ScopeExtractor  ScopeExtractor
	Metrics         Metrics
	Now             func() time.Time
	DefaultTTL      time.Duration
	IdempotencyTTL  time.Duration
}

// Service implements hubv1connect.ApprovalServiceHandler and authv1connect.NotificationChannelServiceHandler.
type Service struct {
	store          Store
	vault          ChannelVault
	notifier       NotificationDispatcher
	wakeup         BatchWakeupPublisher
	lifecycle      LifecyclePublisher
	scopeExtractor ScopeExtractor
	metrics        Metrics
	now            func() time.Time
	defaultTTL     time.Duration
	idempotencyTTL time.Duration
}

var (
	_ hubv1connect.ApprovalServiceHandler             = (*Service)(nil)
	_ authv1connect.NotificationChannelServiceHandler = (*Service)(nil)
)

// NewService constructs an approval Service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Pool == nil && cfg.Store == nil {
		return nil, ErrNilPool
	}
	extractor := cfg.ScopeExtractor
	if extractor == nil {
		extractor = defaultScopeExtractor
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
		idemTTL = defaultIdempotencyTTL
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
		vault:          cfg.Vault,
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

	sessionID, err := parseNonNilUUID(msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	checkpointRaw := strings.TrimSpace(msg.GetCheckpointId())
	if checkpointRaw == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint_id is required for an approval batch"))
	}
	cid, err := parseNonNilUUID(checkpointRaw, "checkpoint_id")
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
		batchID, err = parseNonNilUUID(msg.GetApprovalBatchId(), "approval_batch_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	} else {
		batchID = newUUIDv7()
	}

	if len(msg.GetItems()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("items must not be empty"))
	}
	if len(msg.GetItems()) > maxApprovalBatchItems {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("items must contain at most %d entries", maxApprovalBatchItems))
	}
	if len(msg.GetIdempotencyKey()) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", maxIdempotencyKeyLen))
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
		blkID, err := parseNonNilUUID(item.GetMessageBlockId(), fmt.Sprintf("items[%d].message_block_id", i))
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		var toolID *uuid.UUID
		if strings.TrimSpace(item.GetToolId()) != "" {
			tid, err := parseNonNilUUID(item.GetToolId(), fmt.Sprintf("items[%d].tool_id", i))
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
			ID:                newUUIDv7(),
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
		uuidPtrString(checkpointID),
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
		reqHashParts = append(reqHashParts, it.MessageBlockID.String(), uuidPtrString(it.ToolID), it.ToolName, string(it.ArgumentsSnapshot), rr)
	}
	reqHash := hashStrings(reqHashParts...)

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
			deepLink := BuildApprovalDeepLink(wsID, res.SessionTaskID, sessionID, approvalIDs[0])
			s.notifier.DispatchApprovalBatchAsync(ctx, ApprovalNotification{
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
		parsed, err := parseNonNilUUID(*msg.WorkspaceId, "workspace_id")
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
		parsed, err := parseNonNilUUID(*msg.SessionId, "session_id")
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
		ts, id, err := decodePageCursor(tok)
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
	approvalID, err := parseNonNilUUID(msg.GetApprovalId(), "approval_id")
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
	sessionID, err := parseNonNilUUID(msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var batchID *uuid.UUID
	if msg.ApprovalBatchId != nil && strings.TrimSpace(*msg.ApprovalBatchId) != "" {
		parsed, err := parseNonNilUUID(*msg.ApprovalBatchId, "approval_batch_id")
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
		createdAt, id, err := decodePageCursor(token)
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

	approvalID, err := parseNonNilUUID(msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	targetStatus, err := decisionToDBStatus(msg.GetDecision())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if len(msg.GetIdempotencyKey()) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", maxIdempotencyKeyLen))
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
	reqHash := hashStrings(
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

// ============================================================================
// auth.v1.NotificationChannelService
// ============================================================================

// CreateNotificationChannel registers a notification channel and encrypts secret_plaintext via Vault.
func (s *Service) CreateNotificationChannel(
	ctx context.Context,
	req *connect.Request[authv1.CreateNotificationChannelRequest],
) (*connect.Response[authv1.CreateNotificationChannelResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}
	userID := *scope.UserID

	var wsID *uuid.UUID
	if strings.TrimSpace(msg.GetWorkspaceId()) != "" {
		parsed, err := parseNonNilUUID(msg.GetWorkspaceId(), "workspace_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if scope.WorkspaceID != nil && *scope.WorkspaceID != parsed {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		wsID = &parsed
	} else if scope.WorkspaceID != nil {
		wsCopy := *scope.WorkspaceID
		wsID = &wsCopy
	}

	var deviceID *uuid.UUID
	if strings.TrimSpace(msg.GetDeviceId()) != "" {
		parsed, err := parseNonNilUUID(msg.GetDeviceId(), "device_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		deviceID = &parsed
	}

	ctStr, err := channelTypeToDB(msg.GetChannelType())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	name := strings.TrimSpace(msg.GetName())
	if name == "" || len(name) > maxChannelNameLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name must be 1..%d characters", maxChannelNameLen))
	}

	if len(msg.GetIdempotencyKey()) > maxIdempotencyKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", maxIdempotencyKeyLen))
	}

	rawCfg, err := ChannelConfigToJSON(msg.GetChannelType(), msg.GetConfig(), msg.GetConfigJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	cfgBytes := []byte("{}")
	if strings.TrimSpace(rawCfg) != "" {
		if !json.Valid([]byte(rawCfg)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("config_json must be valid JSON"))
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(rawCfg), &obj); err != nil || obj == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("config_json must be a JSON object"))
		}
		if err := validateChannelConfig(msg.GetChannelType(), obj); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		cfgBytes = []byte(rawCfg)
	}

	var providedSecretID *uuid.UUID
	if strings.TrimSpace(msg.GetSecretId()) != "" {
		parsed, err := parseNonNilUUID(msg.GetSecretId(), "secret_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		providedSecretID = &parsed
	}
	secretPlaintext := msg.GetSecretPlaintext()
	if providedSecretID != nil && secretPlaintext != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot specify both secret_id and secret_plaintext"))
	}
	if secretPlaintext != "" && s.vault == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("vault service is not configured"))
	}

	channelID := newUUIDv7()
	reqHash := hashStrings(
		"CreateNotificationChannel",
		userID.String(),
		uuidPtrString(wsID),
		uuidPtrString(deviceID),
		ctStr,
		name,
		string(cfgBytes),
		uuidPtrString(providedSecretID),
		strconv.FormatBool(msg.GetIsEnabled()),
	)

	rec, _, err := s.store.CreateNotificationChannel(ctx, CreateChannelParams{
		ChannelID:       channelID,
		UserID:          userID,
		WorkspaceID:     wsID,
		DeviceID:        deviceID,
		ChannelTypeDB:   ctStr,
		Name:            name,
		ConfigJSON:      cfgBytes,
		SecretID:        providedSecretID,
		SecretPlaintext: secretPlaintext,
		IsEnabled:       msg.GetIsEnabled(),
		IdempotencyKey:  msg.GetIdempotencyKey(),
		RequestHash:     reqHash,
	}, s.vault)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	return connect.NewResponse(&authv1.CreateNotificationChannelResponse{
		Channel: rec.toProto(),
	}), nil
}

// ListNotificationChannels lists notification channels visible to the authenticated user (never returns secrets).
func (s *Service) ListNotificationChannels(
	ctx context.Context,
	req *connect.Request[authv1.ListNotificationChannelsRequest],
) (*connect.Response[authv1.ListNotificationChannelsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}

	var filterWS *uuid.UUID
	if strings.TrimSpace(req.Msg.GetWorkspaceId()) != "" {
		parsed, err := parseNonNilUUID(req.Msg.GetWorkspaceId(), "workspace_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if scope.WorkspaceID != nil && *scope.WorkspaceID != parsed {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		filterWS = &parsed
	} else if scope.WorkspaceID != nil {
		wsCopy := *scope.WorkspaceID
		filterWS = &wsCopy
	}

	records, err := s.store.ListNotificationChannels(ctx, *scope.UserID, filterWS)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	pbChannels := make([]*authv1.NotificationChannel, 0, len(records))
	for i := range records {
		pbChannels = append(pbChannels, records[i].toProto())
	}
	return connect.NewResponse(&authv1.ListNotificationChannelsResponse{
		Channels: pbChannels,
	}), nil
}

// DeleteNotificationChannel deletes an owned notification channel.
func (s *Service) DeleteNotificationChannel(
	ctx context.Context,
	req *connect.Request[authv1.DeleteNotificationChannelRequest],
) (*connect.Response[authv1.DeleteNotificationChannelResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}

	channelID, err := parseNonNilUUID(req.Msg.GetChannelId(), "channel_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	deleted, err := s.store.DeleteNotificationChannel(ctx, *scope.UserID, scope.WorkspaceID, channelID)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	return connect.NewResponse(&authv1.DeleteNotificationChannelResponse{
		Deleted: deleted,
	}), nil
}

// TestNotificationChannel sends a redacted test message through the specified notification channel.
func (s *Service) TestNotificationChannel(
	ctx context.Context,
	req *connect.Request[authv1.TestNotificationChannelRequest],
) (*connect.Response[authv1.TestNotificationChannelResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}

	channelID, err := parseNonNilUUID(req.Msg.GetChannelId(), "channel_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if s.notifier == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("notification dispatcher is not configured"))
	}

	rec, err := s.store.GetNotificationChannel(ctx, db.Scope{UserID: scope.UserID, WorkspaceID: scope.WorkspaceID}, channelID)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	var secretPlain []byte
	if rec.SecretID != nil {
		if s.vault == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("vault service is not configured"))
		}
		dec, err := s.vault.DecryptSecretSystem(ctx, *rec.SecretID)
		if err != nil {
			return nil, mapPGToConnectError(err)
		}
		secretPlain = dec.Plaintext
		defer clear(secretPlain)
	}

	wsStr := "global"
	if rec.WorkspaceID != nil {
		wsStr = rec.WorkspaceID.String()
	}
	title := strings.TrimSpace(req.Msg.GetTitle())
	if title == "" {
		title = "Agent-Mesh Test Notification"
	}
	body := strings.TrimSpace(req.Msg.GetBody())
	if body == "" {
		body = "Test notification from Agent-Mesh Hub"
	}
	deepLink := fmt.Sprintf("agentmesh://workspace/%s/task/test?approval=%s", wsStr, rec.ID.String())

	payload := SanitizePayload(NotificationPayload{
		EventType:   "notification.test",
		WorkspaceID: wsStr,
		Title:       title,
		Summary:     body,
		DeepLink:    deepLink,
		Timestamp:   s.now().UTC(),
	})

	sendErr := s.notifier.SendTestToChannel(ctx, *rec, secretPlain, payload)
	delivered := sendErr == nil
	var errMsg string
	if sendErr != nil {
		errMsg, _ = protocol.DefaultRedactor.RedactText(sendErr.Error())
	}

	return connect.NewResponse(&authv1.TestNotificationChannelResponse{
		Delivered:    delivered,
		ErrorMessage: errMsg,
		TestedAt:     timestamppb.New(s.now().UTC()),
	}), nil
}

// ============================================================================
// PostgreSQL RLS Store
// ============================================================================

type pgxStore struct {
	pool           *pgxpool.Pool
	now            func() time.Time
	idempotencyTTL time.Duration
}

func (s *pgxStore) CreateApprovalBatch(ctx context.Context, p CreateBatchParams) (*CreateBatchResult, error) {
	var (
		resp          *hubv1.CreateApprovalBatchResponse
		sessionTaskID *uuid.UUID
		replayed      bool
	)

	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureWorkspaceWriteAccess(ctx, tx, p.Scope, p.WorkspaceID); err != nil {
			return err
		}

		if p.IdempotencyKey != "" {
			cached, hit, err := idempotency.AcquireHashed(ctx, tx, p.WorkspaceID, p.IdempotencyKey, "approval.CreateApprovalBatch", p.RequestHash, s.now().UTC(), s.idempotencyTTL)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.CreateApprovalBatchResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached CreateApprovalBatch response: %w", err)
				}
				resp = &out
				replayed = true
				return nil
			}
		}

		var (
			sessStatus string
			sessFence  *int64
			sessDevice *uuid.UUID
		)
		if err := tx.QueryRow(ctx, `
			SELECT task_id, status, execution_fencing_token, device_id
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			p.SessionID, p.WorkspaceID,
		).Scan(&sessionTaskID, &sessStatus, &sessFence, &sessDevice); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if isTerminalSessionStatus(sessStatus) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session is terminal (%s)", sessStatus))
		}
		if p.ExecutionClaimProtocolVersion == ExecutionClaimProtocolVersion {
			if p.Scope.DeviceID == nil || *p.Scope.DeviceID == uuid.Nil {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("execution claim protocol requires an authenticated executing device"))
			}
			if sessDevice == nil || *sessDevice != *p.Scope.DeviceID {
				return connect.NewError(connect.CodePermissionDenied,
					errors.New("execution claim protocol requires the session's assigned executing device"))
			}
		}

		// The epoch frozen onto an approval batch must match the session's live
		// fenced execution epoch (0 when the session is unfenced).
		var currentFence int64
		if sessFence != nil {
			currentFence = *sessFence
		}
		if p.ExpectedFencingToken != currentFence {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("stale_fencing_token: approval epoch %d does not match session epoch %d", p.ExpectedFencingToken, currentFence))
		}

		// Every new approval batch must be pinned to a checkpoint, frozen tree
		// and fencing epoch matching the session (0 is permitted only for an
		// unfenced session; node execution claims require a positive epoch).
		// Legacy rows created before this invariant remain readable and fail
		// closed in runtime/execution-claim recovery; they are never silently
		// accepted for new execution.
		if p.CheckpointID == nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint_id is required for an approval batch"))
		}
		if p.ExpectedGitTreeSHA == nil || strings.TrimSpace(*p.ExpectedGitTreeSHA) == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("expected_git_tree_sha is required for an approval batch"))
		}
		if p.ExpectedFencingToken < 0 {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("expected_fencing_token must be non-negative"))
		}
		var (
			cpSessionID uuid.UUID
			cpTreeSHA   *string
		)
		if err := tx.QueryRow(ctx, `
			SELECT session_id, git_tree_sha
			FROM checkpoints
			WHERE id = $1 AND workspace_id = $2`,
			*p.CheckpointID, p.WorkspaceID,
		).Scan(&cpSessionID, &cpTreeSHA); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint not found"))
			}
			return err
		}
		if cpSessionID != p.SessionID {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint belongs to another session"))
		}
		if cpTreeSHA == nil || strings.TrimSpace(*cpTreeSHA) == "" {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("checkpoint has no tree to bind the approval batch"))
		}
		if *cpTreeSHA != *p.ExpectedGitTreeSHA {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("checkpoint tree %s does not match expected tree %s", *cpTreeSHA, *p.ExpectedGitTreeSHA))
		}

		// Derive and verify every approval item against its authoritative
		// persisted tool_use block. Caller-supplied tool_name/arguments are
		// never trusted without this binding check.
		toolCallIDs := make(map[uuid.UUID]string, len(p.Items))
		for i := range p.Items {
			item := &p.Items[i]
			var (
				blockSessionID uuid.UUID
				blockWorkspace uuid.UUID
				blockType      string
				blockPayload   []byte
				toolCallID     *string
			)
			if err := tx.QueryRow(ctx, `
				SELECT mb.session_id, mb.workspace_id, mb.block_type, mb.payload, mb.tool_call_id
				FROM message_blocks mb
				JOIN messages m ON m.id = mb.message_id AND m.session_id = mb.session_id
				WHERE mb.id = $1`,
				item.MessageBlockID,
			).Scan(&blockSessionID, &blockWorkspace, &blockType, &blockPayload, &toolCallID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodeInvalidArgument,
						fmt.Errorf("items[%d].message_block_id does not belong to this workspace", i))
				}
				return err
			}
			if blockSessionID != p.SessionID || blockWorkspace != p.WorkspaceID {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].message_block_id belongs to another session", i))
			}
			if blockType != "tool_use" {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].message_block_id is not a tool_use block", i))
			}
			if toolCallID == nil || strings.TrimSpace(*toolCallID) == "" {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].message_block_id has no tool_call_id", i))
			}
			derivedName, derivedArgs, err := approvalBindingFromBlockPayload(blockPayload)
			if err != nil {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] authoritative tool_use block is invalid: %w", i, err))
			}
			if strings.TrimSpace(item.ToolName) != derivedName {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] tool_name %q does not match persisted tool_use block %q", i, item.ToolName, derivedName))
			}
			redactedItem, err := redactedCanonicalJSON(item.ArgumentsSnapshot)
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].arguments_snapshot_json must be valid JSON", i))
			}
			redactedBlock, err := redactedCanonicalJSON(derivedArgs)
			if err != nil {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] persisted tool_use arguments are invalid: %w", i, err))
			}
			if !bytes.Equal(redactedItem, redactedBlock) {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] arguments do not match persisted tool_use block", i))
			}
			// Persist the authoritative derived values (already redacted).
			item.ToolName = derivedName
			item.ArgumentsSnapshot, _ = protocol.DefaultRedactor.RedactJSON(derivedArgs)
			toolCallIDs[item.MessageBlockID] = strings.TrimSpace(*toolCallID)
		}

		if sessStatus == "active" {
			if _, err := tx.Exec(ctx, `
				UPDATE sessions
				SET status = 'waiting_approval'
				WHERE id = $1 AND workspace_id = $2 AND status = 'active'`,
				p.SessionID, p.WorkspaceID,
			); err != nil {
				return err
			}
		}

		pbApprovals := make([]*hubv1.ToolApproval, 0, len(p.Items))
		for _, item := range p.Items {
			row, err := scanApprovalRow(tx.QueryRow(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_id,
					requested_by_device_id, requested_by_user_id,
					tool_name, arguments_snapshot, risk_reason, status,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at
				) VALUES (
					$1, $2, $3, $4, $5,
					$6, $7,
					$8, $9, $10, 'pending',
					$11, $12, $13,
					$14, $15
				)
				RETURNING
					id, workspace_id, session_id, message_block_id, tool_id,
					requested_by_device_id, requested_by_user_id,
					tool_name, arguments_snapshot, risk_reason, status,
					modified_arguments, decision_note,
					decided_by_device_id, decided_by_user_id,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at, created_at, decided_at`,
				item.ID, p.WorkspaceID, p.SessionID, item.MessageBlockID, item.ToolID,
				p.RequestedByDeviceID, p.RequestedByUserID,
				item.ToolName, item.ArgumentsSnapshot, item.RiskReason,
				p.CheckpointID, p.ExpectedGitTreeSHA, &p.ExpectedFencingToken,
				&p.ApprovalBatchID, p.ExpiresAt,
			))
			if err != nil {
				return err
			}
			if p.ExecutionClaimProtocolVersion == ExecutionClaimProtocolVersion {
				fingerprint, fpErr := protocol.RedactedJSONFingerprint(item.ArgumentsSnapshot)
				if fpErr != nil {
					return connect.NewError(connect.CodeInternal, fmt.Errorf("derive approval execution fingerprint: %w", fpErr))
				}
				callID := toolCallIDs[item.MessageBlockID]
				if callID == "" {
					return connect.NewError(connect.CodeFailedPrecondition,
						errors.New("approval item has no persisted tool_call_id"))
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO approval_execution_claims (
						approval_id, workspace_id, session_id, device_id, message_block_id,
						tool_call_id, tool_name, arguments_fingerprint, status
					) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'authorized')`,
					item.ID, p.WorkspaceID, p.SessionID, *p.Scope.DeviceID, item.MessageBlockID,
					callID, item.ToolName, fingerprint,
				); err != nil {
					return err
				}
			}
			pbApprovals = append(pbApprovals, row.toProto())
		}

		resp = &hubv1.CreateApprovalBatchResponse{
			ApprovalBatchId: p.ApprovalBatchID.String(),
			Approvals:       pbApprovals,
		}

		if p.IdempotencyKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := idempotency.CompletePayload(ctx, tx, p.WorkspaceID, p.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &CreateBatchResult{
		Response:      resp,
		SessionTaskID: sessionTaskID,
		Replayed:      replayed,
	}, nil
}

func (s *pgxStore) ListPendingApprovals(ctx context.Context, p ListPendingParams) (*ListPendingResult, error) {
	var results []*hubv1.ToolApproval
	var nextToken string

	err := db.WithScopeReadOnlyTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at
			FROM tool_approvals
			WHERE status = 'pending'
			  AND expires_at > now()
			  AND ($1::uuid IS NULL OR workspace_id = $1::uuid)
			  AND ($2::uuid IS NULL OR session_id = $2::uuid)
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3::timestamptz, $4::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $5`,
			p.WorkspaceID, p.SessionID, p.CursorCreatedAt, p.CursorID, p.PageSize+1,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		var collected []approvalRow
		for rows.Next() {
			r, err := scanApprovalRow(rows)
			if err != nil {
				return err
			}
			collected = append(collected, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if len(collected) > p.PageSize {
			last := collected[p.PageSize-1]
			nextToken = encodePageCursor(last.createdAt, last.id)
			collected = collected[:p.PageSize]
		}

		results = make([]*hubv1.ToolApproval, 0, len(collected))
		for i := range collected {
			results = append(results, collected[i].toProto())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ListPendingResult{
		Approvals:     results,
		NextPageToken: nextToken,
	}, nil
}

func (s *pgxStore) GetApproval(ctx context.Context, p GetApprovalParams) (*GetApprovalResult, error) {
	var result *GetApprovalResult

	err := db.WithScopeReadOnlyTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		row, taskID, err := scanApprovalRowTask(tx.QueryRow(ctx, `
			SELECT
				ta.id, ta.workspace_id, ta.session_id, ta.message_block_id, ta.tool_id,
				ta.requested_by_device_id, ta.requested_by_user_id,
				ta.tool_name, ta.arguments_snapshot, ta.risk_reason, ta.status,
				ta.modified_arguments, ta.decision_note,
				ta.decided_by_device_id, ta.decided_by_user_id,
				ta.checkpoint_id, ta.expected_git_tree_sha, ta.expected_fencing_token,
				ta.approval_batch_id, ta.expires_at, ta.created_at, ta.decided_at,
				s.task_id
			FROM tool_approvals ta
			LEFT JOIN sessions s
				ON s.id = ta.session_id AND s.workspace_id = ta.workspace_id
			WHERE ta.workspace_id = $1 AND ta.id = $2`,
			p.WorkspaceID, p.ApprovalID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
			}
			return err
		}

		approval := row.toProto()
		approval.TaskId = uuidPtrString(taskID)
		approval.Decision = approvalDecisionFromDB(row.status)
		// Redact at read time as a defense-in-depth measure over persisted redaction.
		redactedArgs, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetArgumentsSnapshotJson()))
		approval.ArgumentsSnapshotJson = string(redactedArgs)
		if approval.GetModifiedArgumentsJson() != "" {
			redactedMod, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetModifiedArgumentsJson()))
			approval.ModifiedArgumentsJson = string(redactedMod)
		}

		var pending, total int32
		if row.approvalBatchID != nil {
			if err := tx.QueryRow(ctx, `
				SELECT count(*) FILTER (WHERE status = 'pending'), count(*)
				FROM tool_approvals
				WHERE workspace_id = $1 AND session_id = $2 AND approval_batch_id = $3`,
				p.WorkspaceID, row.sessionID, *row.approvalBatchID,
			).Scan(&pending, &total); err != nil {
				return err
			}
		} else {
			total = 1
			if row.status == "pending" {
				pending = 1
			}
		}

		result = &GetApprovalResult{
			Approval:          approval,
			BatchPendingCount: pending,
			BatchTotalCount:   total,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *pgxStore) ListSessionApprovals(ctx context.Context, p ListSessionApprovalsParams) (*ListSessionApprovalsResult, error) {
	if p.Scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("ListSessionApprovals requires an authenticated executing device"))
	}
	var (
		results       []*hubv1.ToolApproval
		fence         *int64
		sessStatus    string
		sessionDevice *uuid.UUID
		nextToken     string
	)
	err := db.WithScopeReadOnlyTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT status, execution_fencing_token, device_id
			FROM sessions
			WHERE workspace_id = $1 AND id = $2`,
			p.WorkspaceID, p.SessionID,
		).Scan(&sessStatus, &fence, &sessionDevice); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		var accessMode string
		if err := tx.QueryRow(ctx, `
			SELECT dw.access_mode
			FROM device_workspaces dw
			JOIN devices d ON d.id = dw.device_id
			WHERE dw.workspace_id = $1
			  AND dw.device_id = $2
			  AND d.status <> 'revoked'`,
			p.WorkspaceID, *p.Scope.DeviceID,
		).Scan(&accessMode); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("device has no workspace grant"))
			}
			return err
		}
		if accessMode != "execute" {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("device access_mode %q cannot read approval recovery state", accessMode))
		}
		if sessionDevice == nil || *sessionDevice != *p.Scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("session is not assigned to this device"))
		}
		pageSize := p.PageSize
		if pageSize <= 0 {
			pageSize = maxPageSize
		}
		if pageSize > maxPageSize {
			pageSize = maxPageSize
		}
		rows, err := tx.Query(ctx, `
			SELECT
				ta.id, ta.workspace_id, ta.session_id, ta.message_block_id, ta.tool_id,
				ta.requested_by_device_id, ta.requested_by_user_id,
				ta.tool_name, ta.arguments_snapshot, ta.risk_reason, ta.status,
				ta.modified_arguments, ta.decision_note,
				ta.decided_by_device_id, ta.decided_by_user_id,
				ta.checkpoint_id, ta.expected_git_tree_sha, ta.expected_fencing_token,
				ta.approval_batch_id, ta.expires_at, ta.created_at, ta.decided_at,
				s.task_id
			FROM tool_approvals ta
			LEFT JOIN sessions s
				ON s.id = ta.session_id AND s.workspace_id = ta.workspace_id
			WHERE ta.workspace_id = $1
			  AND ta.session_id = $2
			  AND ($3::uuid IS NULL OR ta.approval_batch_id = $3::uuid)
			  AND ($5::timestamptz IS NULL OR (ta.created_at, ta.id) < ($5::timestamptz, $6::uuid))
			ORDER BY ta.created_at DESC, ta.id DESC
			LIMIT $4`,
			p.WorkspaceID, p.SessionID, p.BatchID, pageSize+1, p.CursorCreatedAt, p.CursorID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		type scannedApproval struct {
			row    approvalRow
			taskID *uuid.UUID
		}
		var collected []scannedApproval
		for rows.Next() {
			row, taskID, err := scanApprovalRowTask(rows)
			if err != nil {
				return err
			}
			collected = append(collected, scannedApproval{row: row, taskID: taskID})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(collected) > pageSize {
			last := collected[pageSize-1]
			nextToken = encodePageCursor(last.row.createdAt, last.row.id)
			collected = collected[:pageSize]
		}
		for _, item := range collected {
			approval := item.row.toProto()
			approval.TaskId = uuidPtrString(item.taskID)
			approval.Decision = approvalDecisionFromDB(item.row.status)
			redactedArgs, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetArgumentsSnapshotJson()))
			approval.ArgumentsSnapshotJson = string(redactedArgs)
			if approval.GetModifiedArgumentsJson() != "" {
				redactedMod, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetModifiedArgumentsJson()))
				approval.ModifiedArgumentsJson = string(redactedMod)
			}
			results = append(results, approval)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var fenceValue int64
	if fence != nil {
		fenceValue = *fence
	}
	return &ListSessionApprovalsResult{
		Approvals:      results,
		ExecutionFence: fenceValue,
		SessionStatus:  sessStatus,
		NextPageToken:  nextToken,
	}, nil
}

func (s *pgxStore) ResolveApproval(ctx context.Context, p ResolveParams) (*ResolveResult, error) {
	var (
		resp        *hubv1.ResolveApprovalResponse
		wakeupEvent *BatchWakeupEvent
		replayed    bool
	)

	if err := ensureApprovalDecisionUser(ctx, p.Scope); err != nil {
		return nil, err
	}
	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureWorkspaceWriteAccess(ctx, tx, p.Scope, p.WorkspaceID); err != nil {
			return err
		}

		if p.IdempotencyKey != "" {
			cached, hit, err := idempotency.AcquireHashed(ctx, tx, p.WorkspaceID, p.IdempotencyKey, "approval.ResolveApproval", p.RequestHash, s.now().UTC(), s.idempotencyTTL)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.ResolveApprovalResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached ResolveApproval response: %w", err)
				}
				resp = &out
				replayed = true
				// A retry after a commit that failed to publish the wakeup must
				// still deliver it; the event is reconstructed from durable rows
				// instead of being silently skipped by idempotency replay.
				if out.GetBatchWoken() {
					if ev, err := s.reconstructWakeupEventTx(ctx, tx, p.WorkspaceID, p.ApprovalID); err != nil {
						return err
					} else {
						wakeupEvent = ev
					}
				}
				return nil
			}
		}

		existing, err := scanApprovalRow(tx.QueryRow(ctx, `
			SELECT
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at
			FROM tool_approvals
			WHERE workspace_id = $1 AND id = $2`,
			p.WorkspaceID, p.ApprovalID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
			}
			return err
		}

		// Serialize concurrent resolutions on the same session so READ COMMITTED batch completion counts are linearizable.
		var (
			sessionTaskID   *uuid.UUID
			sessionStatus   string
			sessionFenceTok *int64
		)
		if err := tx.QueryRow(ctx, `
			SELECT task_id, status, execution_fencing_token
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			existing.sessionID, p.WorkspaceID,
		).Scan(&sessionTaskID, &sessionStatus, &sessionFenceTok); err != nil {
			return err
		}

		if p.Decision == hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED {
			inputSchema, execConfig, err := lookupToolPolicyMetadata(ctx, tx, p.WorkspaceID, existing.toolID, existing.toolName)
			if err != nil {
				return err
			}
			if err := ValidateModifiedArguments(existing.toolName, inputSchema, execConfig, p.ModifiedArgsJSON); err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
		}

		var modArgParam []byte
		if len(p.ModifiedArgsJSON) > 0 {
			modArgParam = p.ModifiedArgsJSON
		}

		casRow, casErr := scanApprovalRow(tx.QueryRow(ctx, `
			UPDATE tool_approvals
			SET status = $3,
			    modified_arguments = $4,
			    decision_note = $5,
			    decided_by_device_id = $6,
			    decided_by_user_id = $7,
			    decided_at = now()
			WHERE workspace_id = $1
			  AND id = $2
			  AND status = 'pending'
			  AND expires_at > now()
			RETURNING
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at`,
			p.WorkspaceID, p.ApprovalID, p.TargetStatus, modArgParam, p.DecisionNote, p.DecidedByDeviceID, p.DecidedByUserID,
		))

		wonCAS := casErr == nil
		var finalRow approvalRow
		if wonCAS {
			finalRow = casRow
			// Claim protocol v1 creates the authorized claim row atomically at
			// batch creation, bound to the original arguments snapshot. A human
			// MODIFIED_APPROVED decision changes the effective execution
			// arguments, so rebind the still-authorized claim in the same
			// transaction as the CAS win. Legacy approvals (no claim row) and
			// idempotent/conflicting repeats (wonCAS=false) update zero rows and
			// never mutate a consumed or already-resolved claim.
			if p.TargetStatus == "modified_approved" {
				fingerprint, fpErr := protocol.RedactedJSONFingerprint(p.ModifiedArgsJSON)
				if fpErr != nil {
					return connect.NewError(connect.CodeInvalidArgument,
						fmt.Errorf("modified_arguments_json is not valid canonical JSON: %w", fpErr))
				}
				if _, err := tx.Exec(ctx, `
					UPDATE approval_execution_claims
					SET arguments_fingerprint = $2, updated_at = clock_timestamp()
					WHERE approval_id = $1
					  AND workspace_id = $3
					  AND session_id = $4
					  AND status = 'authorized'`,
					p.ApprovalID, fingerprint, p.WorkspaceID, finalRow.sessionID,
				); err != nil {
					return err
				}
			}
		} else {
			if !errors.Is(casErr, pgx.ErrNoRows) {
				return casErr
			}
			finalRow, err = scanApprovalRow(tx.QueryRow(ctx, `
				SELECT
					id, workspace_id, session_id, message_block_id, tool_id,
					requested_by_device_id, requested_by_user_id,
					tool_name, arguments_snapshot, risk_reason, status,
					modified_arguments, decision_note,
					decided_by_device_id, decided_by_user_id,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at, created_at, decided_at
				FROM tool_approvals
				WHERE workspace_id = $1 AND id = $2`,
				p.WorkspaceID, p.ApprovalID,
			))
			if err != nil {
				return err
			}
		}

		var remaining int32
		if finalRow.approvalBatchID != nil {
			if err := tx.QueryRow(ctx, `
				SELECT count(*)::int
				FROM tool_approvals
				WHERE workspace_id = $1
				  AND session_id = $2
				  AND approval_batch_id = $3
				  AND status = 'pending'`,
				p.WorkspaceID, finalRow.sessionID, *finalRow.approvalBatchID,
			).Scan(&remaining); err != nil {
				return err
			}
		} else if finalRow.status == "pending" {
			remaining = 1
		}

		batchWoken := false
		if wonCAS && remaining == 0 {
			batchWoken = true
			var batchApprovals []*hubv1.ToolApproval
			if finalRow.approvalBatchID != nil {
				rows, err := tx.Query(ctx, `
					SELECT
						id, workspace_id, session_id, message_block_id, tool_id,
						requested_by_device_id, requested_by_user_id,
						tool_name, arguments_snapshot, risk_reason, status,
						modified_arguments, decision_note,
						decided_by_device_id, decided_by_user_id,
						checkpoint_id, expected_git_tree_sha, expected_fencing_token,
						approval_batch_id, expires_at, created_at, decided_at
					FROM tool_approvals
					WHERE workspace_id = $1
					  AND session_id = $2
					  AND approval_batch_id = $3
					ORDER BY created_at ASC, id ASC`,
					p.WorkspaceID, finalRow.sessionID, *finalRow.approvalBatchID,
				)
				if err != nil {
					return err
				}
				for rows.Next() {
					r, err := scanApprovalRow(rows)
					if err != nil {
						rows.Close()
						return err
					}
					batchApprovals = append(batchApprovals, r.toProto())
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			} else {
				batchApprovals = []*hubv1.ToolApproval{finalRow.toProto()}
			}

			var sessionPending int32
			if err := tx.QueryRow(ctx, `
				SELECT count(*)::int
				FROM tool_approvals
				WHERE workspace_id = $1
				  AND session_id = $2
				  AND status = 'pending'`,
				p.WorkspaceID, finalRow.sessionID,
			).Scan(&sessionPending); err != nil {
				return err
			}
			if sessionPending == 0 && sessionStatus == "waiting_approval" {
				if _, err := tx.Exec(ctx, `
					UPDATE sessions
					SET status = 'active'
					WHERE id = $1 AND workspace_id = $2 AND status = 'waiting_approval'`,
					finalRow.sessionID, p.WorkspaceID,
				); err != nil {
					return err
				}
			}

			var batchUUID uuid.UUID
			if finalRow.approvalBatchID != nil {
				batchUUID = *finalRow.approvalBatchID
			}
			var expectedTree string
			if finalRow.expectedGitTreeSHA != nil {
				expectedTree = *finalRow.expectedGitTreeSHA
			}
			fencing := finalRow.expectedFencingToken
			if fencing == nil {
				fencing = sessionFenceTok
			}
			resolvedAt := s.now().UTC()
			if finalRow.decidedAt != nil {
				resolvedAt = finalRow.decidedAt.UTC()
			}
			wakeupEvent = &BatchWakeupEvent{
				WorkspaceID:     p.WorkspaceID,
				SessionID:       finalRow.sessionID,
				TaskID:          sessionTaskID,
				ApprovalBatchID: batchUUID,
				CheckpointID:    finalRow.checkpointID,
				ExpectedTreeSHA: expectedTree,
				FencingToken:    fencing,
				Approvals:       batchApprovals,
				ResolvedAt:      resolvedAt,
			}
		} else if !wonCAS && remaining == 0 && isRetryableResolvedStatus(p.TargetStatus, finalRow.status) {
			// The first request may have committed the decision and then failed
			// to publish the wakeup. A retry without an idempotency key still
			// loses the CAS; rebuild the wakeup from durable rows so SSE clients
			// can heal. This path performs no writes: claim/session mutations
			// only happen on the CAS winner.
			ev, rerr := s.reconstructWakeupEventTx(ctx, tx, p.WorkspaceID, p.ApprovalID)
			if rerr != nil {
				return rerr
			}
			wakeupEvent = ev
		}

		resp = &hubv1.ResolveApprovalResponse{
			Approval:                finalRow.toProto(),
			WonCas:                  wonCAS,
			RemainingPendingInBatch: remaining,
			BatchWoken:              batchWoken,
		}

		if p.IdempotencyKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := idempotency.CompletePayload(ctx, tx, p.WorkspaceID, p.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ResolveResult{
		Response:    resp,
		WakeupEvent: wakeupEvent,
		Replayed:    replayed,
	}, nil
}

func (s *pgxStore) reconstructWakeupEventTx(ctx context.Context, tx pgx.Tx, workspaceID, approvalID uuid.UUID) (*BatchWakeupEvent, error) {
	finalRow, err := scanApprovalRow(tx.QueryRow(ctx, `
		SELECT
			id, workspace_id, session_id, message_block_id, tool_id,
			requested_by_device_id, requested_by_user_id,
			tool_name, arguments_snapshot, risk_reason, status,
			modified_arguments, decision_note,
			decided_by_device_id, decided_by_user_id,
			checkpoint_id, expected_git_tree_sha, expected_fencing_token,
			approval_batch_id, expires_at, created_at, decided_at
		FROM tool_approvals
		WHERE workspace_id = $1 AND id = $2`,
		workspaceID, approvalID,
	))
	if err != nil {
		return nil, err
	}

	var (
		sessionTaskID *uuid.UUID
		sessionStatus string
		sessionFence  *int64
	)
	if err := tx.QueryRow(ctx, `
		SELECT task_id, status, execution_fencing_token
		FROM sessions
		WHERE id = $1 AND workspace_id = $2`,
		finalRow.sessionID, workspaceID,
	).Scan(&sessionTaskID, &sessionStatus, &sessionFence); err != nil {
		return nil, err
	}

	var batchApprovals []*hubv1.ToolApproval
	if finalRow.approvalBatchID != nil {
		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at
			FROM tool_approvals
			WHERE workspace_id = $1 AND session_id = $2 AND approval_batch_id = $3
			ORDER BY created_at ASC, id ASC`,
			workspaceID, finalRow.sessionID, *finalRow.approvalBatchID,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r, err := scanApprovalRow(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			batchApprovals = append(batchApprovals, r.toProto())
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		batchApprovals = []*hubv1.ToolApproval{finalRow.toProto()}
	}

	var batchUUID uuid.UUID
	if finalRow.approvalBatchID != nil {
		batchUUID = *finalRow.approvalBatchID
	}
	var expectedTree string
	if finalRow.expectedGitTreeSHA != nil {
		expectedTree = *finalRow.expectedGitTreeSHA
	}
	fencing := finalRow.expectedFencingToken
	if fencing == nil {
		fencing = sessionFence
	}
	resolvedAt := s.now().UTC()
	if finalRow.decidedAt != nil {
		resolvedAt = finalRow.decidedAt.UTC()
	}
	return &BatchWakeupEvent{
		WorkspaceID:     workspaceID,
		SessionID:       finalRow.sessionID,
		TaskID:          sessionTaskID,
		ApprovalBatchID: batchUUID,
		CheckpointID:    finalRow.checkpointID,
		ExpectedTreeSHA: expectedTree,
		FencingToken:    fencing,
		Approvals:       batchApprovals,
		ResolvedAt:      resolvedAt,
	}, nil
}

func (s *pgxStore) ReconcileExpiredApprovals(ctx context.Context, limit int32) ([]ExpiredApprovalSession, error) {
	var out []ExpiredApprovalSession
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Keep the global lock order identical to ResolveApproval and
		// ClaimApprovalExecution: sessions -> tool_approvals. Select candidate
		// expired approval ids without locking them, lock their sessions in id
		// order (skipping rows another transaction is resolving), and only then
		// expire approvals owned by the locked sessions.
		candidateRows, err := tx.Query(ctx, `
			SELECT a.id
			FROM tool_approvals a
			WHERE a.status = 'pending' AND a.expires_at <= clock_timestamp()
			ORDER BY a.expires_at, a.id
			LIMIT $1`, limit)
		if err != nil {
			return err
		}
		var candidateIDs []uuid.UUID
		for candidateRows.Next() {
			var id uuid.UUID
			if err := candidateRows.Scan(&id); err != nil {
				candidateRows.Close()
				return err
			}
			candidateIDs = append(candidateIDs, id)
		}
		candidateRows.Close()
		if err := candidateRows.Err(); err != nil {
			return err
		}

		if len(candidateIDs) > 0 {
			sessionRows, err := tx.Query(ctx, `
				SELECT s.id
				FROM sessions s
				WHERE EXISTS (
					SELECT 1 FROM tool_approvals a
					WHERE a.id = ANY($1::uuid[]) AND a.session_id = s.id
				)
				ORDER BY s.id
				FOR UPDATE OF s SKIP LOCKED`, candidateIDs)
			if err != nil {
				return err
			}
			var lockedSessionIDs []uuid.UUID
			for sessionRows.Next() {
				var id uuid.UUID
				if err := sessionRows.Scan(&id); err != nil {
					sessionRows.Close()
					return err
				}
				lockedSessionIDs = append(lockedSessionIDs, id)
			}
			sessionRows.Close()
			if err := sessionRows.Err(); err != nil {
				return err
			}

			if len(lockedSessionIDs) > 0 {
				if _, err := tx.Exec(ctx, `
					UPDATE tool_approvals a
					SET status = 'expired', decided_at = clock_timestamp()
					WHERE a.id = ANY($1::uuid[])
					  AND a.session_id = ANY($2::uuid[])
					  AND a.status = 'pending'
					  AND a.expires_at <= clock_timestamp()`,
					candidateIDs, lockedSessionIDs); err != nil {
					return err
				}
			}
		}

		rows, err := tx.Query(ctx, `
			UPDATE sessions s
			SET status = 'active'
			WHERE s.id IN (
				SELECT x.id FROM sessions x
				WHERE x.status = 'waiting_approval'
				  AND NOT EXISTS (
				      SELECT 1 FROM tool_approvals a
				      WHERE a.session_id = x.id AND a.status = 'pending'
				  )
				ORDER BY x.id
				FOR UPDATE SKIP LOCKED
				LIMIT $1
			)
			RETURNING s.id, s.workspace_id, s.task_id`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec ExpiredApprovalSession
			if err := rows.Scan(&rec.SessionID, &rec.WorkspaceID, &rec.TaskID); err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// isRetryableResolvedStatus reports whether a CAS-losing ResolveApproval
// request matches the durable resolved decision and can safely re-publish the
// batch wakeup. Pending/expired/cancelled rows are never treated as retries.
func isRetryableResolvedStatus(targetStatus, persistedStatus string) bool {
	if targetStatus != persistedStatus {
		return false
	}
	switch persistedStatus {
	case "approved", "modified_approved", "rejected":
		return true
	default:
		return false
	}
}

func (s *pgxStore) CreateNotificationChannel(ctx context.Context, p CreateChannelParams, v ChannelVault) (*ChannelRecord, bool, error) {
	var userRole string
	if p.WorkspaceID != nil {
		checkScope := db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}
		err := db.WithScopeReadOnlyTx(ctx, s.pool, checkScope, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `
				SELECT role
				FROM workspace_members
				WHERE workspace_id = $1 AND user_id = $2`,
				*p.WorkspaceID, p.UserID,
			).Scan(&userRole); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodePermissionDenied, errors.New("user is not a member of workspace"))
				}
				return err
			}

			if p.SecretID != nil {
				var dummy int
				if err := tx.QueryRow(ctx, `SELECT 1 FROM secrets WHERE id = $1`, *p.SecretID).Scan(&dummy); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return connect.NewError(connect.CodePermissionDenied, errors.New("secret_id not accessible in workspace"))
					}
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	} else if p.SecretID != nil {
		return nil, false, connect.NewError(connect.CodePermissionDenied, errors.New("global notification channel cannot bind an existing secret_id; provide secret_plaintext instead"))
	}

	secretID := p.SecretID
	var createdSecretID uuid.UUID
	if p.SecretPlaintext != "" {
		secInput := vault.CreateSecretInput{
			WorkspaceID:     p.WorkspaceID,
			Name:            fmt.Sprintf("notify-channel-%s", p.ChannelID.String()),
			SecretType:      "endpoint_token",
			Plaintext:       []byte(p.SecretPlaintext),
			CreatedByUserID: &p.UserID,
		}
		var (
			meta *vault.SecretMetadata
			err  error
		)
		if p.WorkspaceID != nil && (userRole == "owner" || userRole == "admin") {
			meta, err = v.EncryptAndStore(ctx, db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}, secInput)
		} else {
			meta, err = v.EncryptAndStoreSystem(ctx, secInput)
		}
		if err != nil {
			return nil, false, err
		}
		secretID = &meta.ID
		createdSecretID = meta.ID
	}

	var (
		rec        ChannelRecord
		cachedResp *authv1.CreateNotificationChannelResponse
	)
	insertFn := func(ctx context.Context, tx pgx.Tx) error {
		// Acquire the idempotency key in the same transaction that inserts the
		// channel: a failed insert rolls the claim back, so a stuck in_progress
		// key can never block retries for the whole TTL.
		if p.WorkspaceID != nil && p.IdempotencyKey != "" {
			cached, hit, err := idempotency.AcquireHashed(ctx, tx, *p.WorkspaceID, p.IdempotencyKey, "notify.CreateNotificationChannel", p.RequestHash, s.now().UTC(), s.idempotencyTTL)
			if err != nil {
				return err
			}
			if hit {
				var out authv1.CreateNotificationChannelResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached CreateNotificationChannel response: %w", err)
				}
				cachedResp = &out
				return nil
			}
		}

		var err error
		rec, err = scanChannelRow(tx.QueryRow(ctx, `
			INSERT INTO notification_channels (
				id, user_id, workspace_id, device_id, channel_type,
				name, config, secret_id, is_enabled
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9
			)
			RETURNING
				id, user_id, workspace_id, device_id, channel_type,
				name, config, secret_id, is_enabled, created_at, updated_at`,
			p.ChannelID, p.UserID, p.WorkspaceID, p.DeviceID, p.ChannelTypeDB,
			p.Name, p.ConfigJSON, secretID, p.IsEnabled,
		))
		if err != nil {
			return err
		}
		if p.WorkspaceID != nil && p.IdempotencyKey != "" {
			payload, err := protojson.Marshal(&authv1.CreateNotificationChannelResponse{
				Channel: rec.toProto(),
			})
			if err != nil {
				return err
			}
			if err := idempotency.CompletePayload(ctx, tx, *p.WorkspaceID, p.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  p.WorkspaceID,
			Source:       audit.SourceNotification,
			EventType:    "notification.channel_created",
			Actor:        audit.UserActor(p.UserID),
			ResourceType: "notification_channel",
			ResourceID:   &rec.ID,
			Summary:      "notification channel created: " + p.ChannelTypeDB,
			Payload:      map[string]any{"channel_type": p.ChannelTypeDB, "is_enabled": p.IsEnabled},
			SourceID:     p.ChannelID.String(),
		}); err != nil {
			return err
		}
		return nil
	}

	var err error
	if p.WorkspaceID != nil {
		err = db.WithScopeTx(ctx, s.pool, db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}, insertFn)
	} else {
		err = db.WithSystemTx(ctx, s.pool, insertFn)
	}
	if err != nil || cachedResp != nil {
		// Compensate the freshly created Vault secret: on a replay the cached
		// channel already references its original secret, and on failure there is
		// no channel to reference this one.
		if createdSecretID != uuid.Nil {
			s.deleteSecretSystem(ctx, createdSecretID)
		}
	}
	if err != nil {
		return nil, false, err
	}
	if cachedResp != nil {
		rec = protoToChannelRecord(cachedResp.GetChannel())
		return &rec, true, nil
	}
	return &rec, false, nil
}

// deleteSecretSystem removes an orphaned channel secret without RLS scoping.
// Best effort: the channel row is already gone, so a failure only leaves an
// unreferenced secret rather than breaking the user-visible operation.
func (s *pgxStore) deleteSecretSystem(ctx context.Context, secretID uuid.UUID) {
	if secretID == uuid.Nil {
		return
	}
	_ = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, secretID)
		return err
	})
}

func (s *pgxStore) ListNotificationChannels(ctx context.Context, userID uuid.UUID, filterWS *uuid.UUID) ([]ChannelRecord, error) {
	readScope := db.Scope{UserID: &userID, WorkspaceID: filterWS}
	var out []ChannelRecord
	err := db.WithScopeReadOnlyTx(ctx, s.pool, readScope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, user_id, workspace_id, device_id, channel_type,
			       name, config, secret_id, is_enabled, created_at, updated_at
			FROM notification_channels
			WHERE ($1::uuid IS NULL OR workspace_id = $1::uuid)
			ORDER BY created_at ASC, id ASC`,
			filterWS,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			rec, err := scanChannelRow(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *pgxStore) DeleteNotificationChannel(ctx context.Context, userID uuid.UUID, scopeWS *uuid.UUID, channelID uuid.UUID) (bool, error) {
	var found bool
	var targetWS *uuid.UUID
	err := db.WithScopeReadOnlyTx(ctx, s.pool, db.Scope{UserID: &userID}, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT workspace_id
			FROM notification_channels
			WHERE id = $1`,
			channelID,
		).Scan(&targetWS)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if scopeWS != nil && (targetWS == nil || *scopeWS != *targetWS) {
		return false, connect.NewError(connect.CodePermissionDenied, errors.New("channel does not belong to authenticated workspace scope"))
	}

	var deleted bool
	var secretID *uuid.UUID
	var channelName, channelType string
	auditDeleted := func(ctx context.Context, tx pgx.Tx) error {
		wsPtr := targetWS
		return audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  wsPtr,
			Source:       audit.SourceNotification,
			EventType:    "notification.channel_deleted",
			Actor:        audit.UserActor(userID),
			ResourceType: "notification_channel",
			ResourceID:   &channelID,
			Summary:      "notification channel deleted: " + channelType,
			Payload:      map[string]any{"channel_type": channelType, "name": channelName},
			SourceID:     channelID.String(),
		})
	}
	if targetWS != nil {
		err = db.WithScopeTx(ctx, s.pool, db.Scope{UserID: &userID, WorkspaceID: targetWS}, func(ctx context.Context, tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `DELETE FROM notification_channels WHERE id = $1 RETURNING secret_id, name, channel_type`, channelID).Scan(&secretID, &channelName, &channelType)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			deleted = true
			return auditDeleted(ctx, tx)
		})
	} else {
		err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `DELETE FROM notification_channels WHERE id = $1 AND user_id = $2 AND workspace_id IS NULL RETURNING secret_id, name, channel_type`, channelID, userID).Scan(&secretID, &channelName, &channelType)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			deleted = true
			return auditDeleted(ctx, tx)
		})
	}
	if err != nil {
		return false, err
	}
	if deleted && secretID != nil {
		// Only remove the dedicated secret this channel created; a user-supplied
		// secret_id may be shared with other channels.
		s.deleteChannelSecretSystem(ctx, *secretID, channelID)
	}
	return deleted, nil
}

// deleteChannelSecretSystem removes the dedicated secret a channel created
// (named notify-channel-<channelID>). Best effort: the channel row is already
// gone, so a failure only leaves an unreferenced secret.
func (s *pgxStore) deleteChannelSecretSystem(ctx context.Context, secretID, channelID uuid.UUID) {
	if secretID == uuid.Nil {
		return
	}
	_ = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1 AND name = $2`,
			secretID, "notify-channel-"+channelID.String())
		return err
	})
}

func (s *pgxStore) GetNotificationChannel(ctx context.Context, scope db.Scope, channelID uuid.UUID) (*ChannelRecord, error) {
	var rec ChannelRecord
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		row, err := scanChannelRow(tx.QueryRow(ctx, `
			SELECT id, user_id, workspace_id, device_id, channel_type,
			       name, config, secret_id, is_enabled, created_at, updated_at
			FROM notification_channels
			WHERE id = $1`,
			channelID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("notification channel not found"))
			}
			return err
		}
		rec = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// ============================================================================
// Modified Arguments Re-Validation (JSON Schema + Unbypassable Hard Policy)
// ============================================================================

var pathLikeFieldNames = map[string]struct{}{
	"path":          {},
	"file_path":     {},
	"filepath":      {},
	"target_path":   {},
	"dest_path":     {},
	"source_path":   {},
	"src_path":      {},
	"cwd":           {},
	"working_dir":   {},
	"worktree_path": {},
	"dir":           {},
	"directory":     {},
	"file":          {},
	"files":         {},
	"paths":         {},
	"destination":   {},
	"src":           {},
	"dest":          {},
}

var commandLikeFieldNames = map[string]struct{}{
	"command": {},
	"cmd":     {},
	"script":  {},
}

var dangerousExecutables = map[string]struct{}{
	"sudo":     {},
	"su":       {},
	"doas":     {},
	"mkfs":     {},
	"fdisk":    {},
	"parted":   {},
	"dd":       {},
	"shutdown": {},
	"reboot":   {},
	"halt":     {},
	"poweroff": {},
	"init":     {},
	"insmod":   {},
	"rmmod":    {},
	"modprobe": {},
	"nc":       {},
	"ncat":     {},
	"netcat":   {},
	"socat":    {},
	"eval":     {},
	"exec":     {},
	"source":   {},
}

// ValidateModifiedArguments enforces tools.input_schema compliance and unbypassable hard policy
// constraints (forbidden paths, dangerous shell AST patterns, schema type mismatches).
func ValidateModifiedArguments(toolName string, inputSchemaRaw, execConfigRaw, modifiedArgsRaw []byte) error {
	trimmed := bytes.TrimSpace(modifiedArgsRaw)
	if len(trimmed) == 0 {
		return errors.New("modified_arguments_json must not be empty")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return fmt.Errorf("modified_arguments_json is invalid JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("modified_arguments_json must contain a single JSON value")
	}
	argsObj, ok := parsed.(map[string]any)
	if !ok {
		return errors.New("modified_arguments_json must be a JSON object")
	}

	// 1. Validate against tools.input_schema when present and non-empty.
	if len(bytes.TrimSpace(inputSchemaRaw)) > 0 {
		decSchema := json.NewDecoder(bytes.NewReader(inputSchemaRaw))
		decSchema.UseNumber()
		var schemaObj map[string]any
		if err := decSchema.Decode(&schemaObj); err != nil {
			// Fail closed: a corrupted tool schema must not silently bypass
			// argument validation for a human-modified approval.
			return fmt.Errorf("tool input_schema is invalid JSON: %w", err)
		}
		if len(schemaObj) > 0 {
			if err := validateJSONAgainstSchema("$", argsObj, schemaObj); err != nil {
				return fmt.Errorf("modified_arguments_json schema validation failed: %w", err)
			}
		}
	}

	// 2. Enforce optional execution_config deny_patterns if configured on the tool.
	if len(bytes.TrimSpace(execConfigRaw)) > 0 {
		var execCfg struct {
			DenyPatterns []string `json:"deny_patterns"`
		}
		if err := json.Unmarshal(execConfigRaw, &execCfg); err == nil && len(execCfg.DenyPatterns) > 0 {
			lowerRaw := strings.ToLower(string(trimmed))
			for _, pat := range execCfg.DenyPatterns {
				p := strings.ToLower(strings.TrimSpace(pat))
				if p != "" && strings.Contains(lowerRaw, p) {
					return fmt.Errorf("modified_arguments_json violates tool deny_patterns (%q)", pat)
				}
			}
		}
	}

	// 3. Enforce unbypassable hard policy constraints across all arguments.
	return enforceHardPolicyConstraints(strings.ToLower(strings.TrimSpace(toolName)), argsObj)
}

func enforceHardPolicyConstraints(toolName string, args map[string]any) error {
	return walkHardPolicyValue("", toolName, args)
}

func walkHardPolicyValue(fieldName, toolName string, val any) error {
	switch v := val.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := walkHardPolicyValue(strings.ToLower(strings.TrimSpace(k)), toolName, v[k]); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := walkHardPolicyValue(fieldName, toolName, item); err != nil {
				return err
			}
		}
	case string:
		if strings.ContainsRune(v, '\x00') {
			return errors.New("hard policy violation: NUL byte in argument")
		}
		if _, isPath := pathLikeFieldNames[fieldName]; isPath {
			if err := validateHardPath(fieldName, v); err != nil {
				return err
			}
		}
		if _, isCmd := commandLikeFieldNames[fieldName]; isCmd || ((toolName == "bash" || toolName == "shell" || toolName == "local_cli") && fieldName == "command") {
			if err := validateHardShellCommand(v); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateHardPath(field, p string) error {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return nil
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return fmt.Errorf("hard policy violation: NUL byte in %s", field)
	}
	if strings.HasPrefix(trimmed, "~") {
		return fmt.Errorf("hard policy violation: home directory expansion forbidden in %s (%q)", field, trimmed)
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) || hasWindowsDrivePrefix(trimmed) {
		return fmt.Errorf("hard policy violation: absolute path forbidden in %s (%q)", field, trimmed)
	}

	slash := strings.ReplaceAll(trimmed, `\`, "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return fmt.Errorf("hard policy violation: path traversal '..' forbidden in %s (%q)", field, trimmed)
		}
	}
	clean := filepath.ToSlash(filepath.Clean(slash))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("hard policy violation: path traversal forbidden in %s (%q)", field, trimmed)
	}

	if isSensitiveForbiddenPath(slash) || isSensitiveForbiddenPath(clean) {
		return fmt.Errorf("hard policy violation: forbidden sensitive path in %s (%q)", field, trimmed)
	}
	return nil
}

// hasTraversalSegment reports whether p contains a ".." path segment. Substring matching
// would reject legitimate arguments such as Go's "./..." wildcard.
func hasTraversalSegment(p string) bool {
	normalized := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':'
}

func isSensitiveForbiddenPath(slashPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(slashPath))
	if lower == "" {
		return false
	}
	for _, prefix := range []string{"/etc/", "/proc/", "/sys/", "/dev/", "/root/", "etc/", "proc/", "sys/", "dev/"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	if strings.Contains(lower, "/.ssh/") || strings.HasPrefix(lower, ".ssh/") || lower == ".ssh" {
		return true
	}
	if strings.Contains(lower, "/.git/config") || lower == ".git/config" || strings.Contains(lower, "/.git/hooks") || strings.HasPrefix(lower, ".git/hooks") {
		return true
	}

	for _, seg := range strings.Split(lower, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".env" || strings.HasPrefix(seg, ".env.") {
			return true
		}
		if strings.HasSuffix(seg, ".pem") || strings.HasSuffix(seg, ".key") || seg == "id_rsa" || seg == "id_ed25519" {
			return true
		}
	}
	return false
}

func validateHardShellCommand(cmd string) error {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return errors.New("hard policy violation: shell command must not be empty")
	}

	ast := policy.AnalyzeShellCommand(trimmed)
	if ast.ParseErr != nil {
		return fmt.Errorf("hard policy violation: unparseable shell command: %w", ast.ParseErr)
	}
	if ast.RequiresApproval() {
		return fmt.Errorf("hard policy violation: dangerous shell AST pattern (%s)", strings.Join(ast.Reasons, "; "))
	}

	baseExe := strings.ToLower(filepath.Base(strings.ReplaceAll(ast.Command, `\`, "/")))
	if _, forbidden := dangerousExecutables[baseExe]; forbidden {
		return fmt.Errorf("hard policy violation: forbidden executable %q", ast.Command)
	}

	if baseExe == "rm" {
		hasRecursiveOrForce := false
		for _, arg := range ast.Args[1:] {
			la := strings.ToLower(arg)
			if la == "--recursive" || la == "--force" || (strings.HasPrefix(la, "-") && !strings.HasPrefix(la, "--") && (strings.ContainsRune(la, 'r') || strings.ContainsRune(la, 'f'))) {
				hasRecursiveOrForce = true
				break
			}
		}
		if hasRecursiveOrForce {
			for _, arg := range ast.Args[1:] {
				if strings.HasPrefix(arg, "-") {
					continue
				}
				if arg == "/" || arg == "/*" || arg == "~" || strings.HasPrefix(arg, "~/") || strings.Contains(arg, "..") || arg == "." || arg == "*" {
					return fmt.Errorf("hard policy violation: destructive rm target %q", arg)
				}
			}
		}
	}

	for _, arg := range ast.Args[1:] {
		if strings.HasPrefix(arg, "~") || hasTraversalSegment(arg) || isSensitiveForbiddenPath(arg) {
			return fmt.Errorf("hard policy violation: forbidden path argument %q", arg)
		}
		if strings.HasPrefix(arg, "/") && !strings.HasPrefix(arg, "/tmp/") {
			return fmt.Errorf("hard policy violation: absolute path argument %q", arg)
		}
	}

	return nil
}

func validateJSONAgainstSchema(path string, val any, schema map[string]any) error {
	if len(schema) == 0 {
		return nil
	}

	if rawType, hasType := schema["type"]; hasType {
		if !matchesSchemaType(val, rawType) {
			return fmt.Errorf("%s: value %T does not match schema type %v", path, val, rawType)
		}
	}

	if rawEnum, hasEnum := schema["enum"]; hasEnum {
		if enumSlice, ok := rawEnum.([]any); ok && len(enumSlice) > 0 {
			matched := false
			for _, candidate := range enumSlice {
				if jsonValuesEqual(val, candidate) {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("%s: value %v is not in enum %v", path, val, enumSlice)
			}
		}
	}

	switch typed := val.(type) {
	case map[string]any:
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				reqKey, ok := r.(string)
				if !ok {
					continue
				}
				if _, exists := typed[reqKey]; !exists {
					return fmt.Errorf("%s.%s: missing required property", path, reqKey)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, propVal := range typed {
			if props != nil {
				if propSchemaRaw, exists := props[k]; exists {
					if propSchema, ok := propSchemaRaw.(map[string]any); ok {
						if err := validateJSONAgainstSchema(path+"."+k, propVal, propSchema); err != nil {
							return err
						}
					}
					continue
				}
			}
			if addRaw, hasAdd := schema["additionalProperties"]; hasAdd {
				switch addCfg := addRaw.(type) {
				case bool:
					if !addCfg {
						return fmt.Errorf("%s.%s: additional property is not allowed", path, k)
					}
				case map[string]any:
					if err := validateJSONAgainstSchema(path+"."+k, propVal, addCfg); err != nil {
						return err
					}
				}
			}
		}

	case []any:
		if minItems, ok := asInt64(schema["minItems"]); ok && int64(len(typed)) < minItems {
			return fmt.Errorf("%s: array length %d < minItems %d", path, len(typed), minItems)
		}
		if maxItems, ok := asInt64(schema["maxItems"]); ok && int64(len(typed)) > maxItems {
			return fmt.Errorf("%s: array length %d > maxItems %d", path, len(typed), maxItems)
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for idx, item := range typed {
				if err := validateJSONAgainstSchema(fmt.Sprintf("%s[%d]", path, idx), item, itemSchema); err != nil {
					return err
				}
			}
		}

	case string:
		runeLen := int64(utf8.RuneCountInString(typed))
		if minLen, ok := asInt64(schema["minLength"]); ok && runeLen < minLen {
			return fmt.Errorf("%s: string length %d < minLength %d", path, runeLen, minLen)
		}
		if maxLen, ok := asInt64(schema["maxLength"]); ok && runeLen > maxLen {
			return fmt.Errorf("%s: string length %d > maxLength %d", path, runeLen, maxLen)
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			re, err := regexp.Compile(pat)
			if err == nil && !re.MatchString(typed) {
				return fmt.Errorf("%s: string does not match pattern %q", path, pat)
			}
		}

	case json.Number, float64, int64:
		num, ok := asFloat64(typed)
		if ok {
			if minVal, ok := asFloat64(schema["minimum"]); ok && num < minVal {
				return fmt.Errorf("%s: value %v < minimum %v", path, num, minVal)
			}
			if maxVal, ok := asFloat64(schema["maximum"]); ok && num > maxVal {
				return fmt.Errorf("%s: value %v > maximum %v", path, num, maxVal)
			}
			if exMin, ok := asFloat64(schema["exclusiveMinimum"]); ok && num <= exMin {
				return fmt.Errorf("%s: value %v <= exclusiveMinimum %v", path, num, exMin)
			}
			if exMax, ok := asFloat64(schema["exclusiveMaximum"]); ok && num >= exMax {
				return fmt.Errorf("%s: value %v >= exclusiveMaximum %v", path, num, exMax)
			}
		}
	}

	return nil
}

func matchesSchemaType(val any, rawType any) bool {
	switch t := rawType.(type) {
	case string:
		return matchesSingleType(val, t)
	case []any:
		for _, item := range t {
			if ts, ok := item.(string); ok && matchesSingleType(val, ts) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func matchesSingleType(val any, want string) bool {
	switch want {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "number":
		_, ok := asFloat64(val)
		return ok
	case "integer":
		switch n := val.(type) {
		case json.Number:
			s := n.String()
			if !strings.ContainsAny(s, ".eE") {
				_, err := strconv.ParseInt(s, 10, 64)
				return err == nil
			}
			f, err := n.Float64()
			return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
		case float64:
			return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
		case int64, int:
			return true
		default:
			return false
		}
	default:
		return true
	}
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		if math.Trunc(n) == n {
			return int64(n), true
		}
		return 0, false
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func asFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

func jsonValuesEqual(a, b any) bool {
	fa, aNum := asFloat64(a)
	fb, bNum := asFloat64(b)
	if aNum && bNum {
		return fa == fb
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ba, bb)
}

// ============================================================================
// Internal Helpers
// ============================================================================

func (s *Service) resolveRequiredWorkspaceScope(ctx context.Context, reqWorkspaceID string) (db.Scope, uuid.UUID, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil && scope.DeviceID == nil {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated principal"))
	}

	var reqWS *uuid.UUID
	if strings.TrimSpace(reqWorkspaceID) != "" {
		parsed, err := parseNonNilUUID(reqWorkspaceID, "workspace_id")
		if err != nil {
			return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		reqWS = &parsed
	}

	if scope.WorkspaceID != nil && reqWS != nil && *scope.WorkspaceID != *reqWS {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	if scope.WorkspaceID == nil {
		if reqWS == nil {
			return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
		}
		scope.WorkspaceID = reqWS
	}
	return scope, *scope.WorkspaceID, nil
}

func actorIDsFromContext(ctx context.Context, scope db.Scope) (*uuid.UUID, *uuid.UUID) {
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		return p.UserID, p.DeviceID
	}
	return scope.UserID, scope.DeviceID
}

// ensureApprovalDecisionUser fail-closes approval decisions to human workspace
// users (owner/admin/member). Devices may create approval batches and read
// approvals, but must never approve or reject on their own.
func ensureApprovalDecisionUser(ctx context.Context, scope db.Scope) error {
	if scope.DeviceID != nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("approval decisions require a workspace user"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("approval decisions require a workspace user"))
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		if p.IsDevice || !p.IsUser {
			return connect.NewError(connect.CodePermissionDenied, errors.New("approval decisions require a workspace user"))
		}
		switch p.UserRole {
		case "", "owner", "admin", "member":
		default:
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("workspace role %q cannot decide approvals", p.UserRole))
		}
	}
	return nil
}

func ensureWorkspaceWriteAccess(ctx context.Context, tx pgx.Tx, scope db.Scope, wsID uuid.UUID) error {
	if scope.UserID != nil {
		var role string
		err := tx.QueryRow(ctx, `
			SELECT role
			FROM workspace_members
			WHERE workspace_id = $1 AND user_id = $2`,
			wsID, *scope.UserID,
		).Scan(&role)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("user is not a member of workspace"))
			}
			return err
		}
		if role != "owner" && role != "admin" && role != "member" {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("workspace role %q cannot mutate approvals", role))
		}
		return nil
	}
	if scope.DeviceID != nil {
		var accessMode string
		err := tx.QueryRow(ctx, `
			SELECT access_mode
			FROM device_workspaces
			WHERE workspace_id = $1 AND device_id = $2`,
			wsID, *scope.DeviceID,
		).Scan(&accessMode)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to workspace"))
			}
			return err
		}
		if accessMode != "execute" {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("device access_mode %q cannot mutate approvals", accessMode))
		}
		return nil
	}
	return connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated principal"))
}

func lookupToolPolicyMetadata(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, toolID *uuid.UUID, toolName string) ([]byte, []byte, error) {
	var schema, execCfg []byte
	if toolID != nil {
		err := tx.QueryRow(ctx, `
			SELECT input_schema, execution_config
			FROM tools
			WHERE id = $1`,
			*toolID,
		).Scan(&schema, &execCfg)
		if err == nil {
			return schema, execCfg, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}
	if strings.TrimSpace(toolName) != "" {
		err := tx.QueryRow(ctx, `
			SELECT input_schema, execution_config
			FROM tools
			WHERE (workspace_id = $1 OR workspace_id IS NULL)
			  AND name = $2
			ORDER BY workspace_id NULLS LAST
			LIMIT 1`,
			wsID, toolName,
		).Scan(&schema, &execCfg)
		if err == nil {
			return schema, execCfg, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

type approvalRow struct {
	id                   uuid.UUID
	workspaceID          uuid.UUID
	sessionID            uuid.UUID
	messageBlockID       uuid.UUID
	toolID               *uuid.UUID
	requestedByDeviceID  *uuid.UUID
	requestedByUserID    *uuid.UUID
	toolName             string
	argumentsSnapshot    []byte
	riskReason           *string
	status               string
	modifiedArguments    []byte
	decisionNote         *string
	decidedByDeviceID    *uuid.UUID
	decidedByUserID      *uuid.UUID
	checkpointID         *uuid.UUID
	expectedGitTreeSHA   *string
	expectedFencingToken *int64
	approvalBatchID      *uuid.UUID
	expiresAt            time.Time
	createdAt            time.Time
	decidedAt            *time.Time
}

func scanApprovalRow(row pgx.Row) (approvalRow, error) {
	var r approvalRow
	err := row.Scan(
		&r.id,
		&r.workspaceID,
		&r.sessionID,
		&r.messageBlockID,
		&r.toolID,
		&r.requestedByDeviceID,
		&r.requestedByUserID,
		&r.toolName,
		&r.argumentsSnapshot,
		&r.riskReason,
		&r.status,
		&r.modifiedArguments,
		&r.decisionNote,
		&r.decidedByDeviceID,
		&r.decidedByUserID,
		&r.checkpointID,
		&r.expectedGitTreeSHA,
		&r.expectedFencingToken,
		&r.approvalBatchID,
		&r.expiresAt,
		&r.createdAt,
		&r.decidedAt,
	)
	return r, err
}

// scanApprovalRowTask scans an approval row followed by the session task_id.
func scanApprovalRowTask(row pgx.Row) (approvalRow, *uuid.UUID, error) {
	var (
		r      approvalRow
		taskID *uuid.UUID
	)
	err := row.Scan(
		&r.id,
		&r.workspaceID,
		&r.sessionID,
		&r.messageBlockID,
		&r.toolID,
		&r.requestedByDeviceID,
		&r.requestedByUserID,
		&r.toolName,
		&r.argumentsSnapshot,
		&r.riskReason,
		&r.status,
		&r.modifiedArguments,
		&r.decisionNote,
		&r.decidedByDeviceID,
		&r.decidedByUserID,
		&r.checkpointID,
		&r.expectedGitTreeSHA,
		&r.expectedFencingToken,
		&r.approvalBatchID,
		&r.expiresAt,
		&r.createdAt,
		&r.decidedAt,
		&taskID,
	)
	return r, taskID, err
}

func approvalDecisionFromDB(status string) hubv1.ApprovalDecision {
	switch status {
	case "approved":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED
	case "modified_approved":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED
	case "rejected":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED
	default:
		return hubv1.ApprovalDecision_APPROVAL_DECISION_UNSPECIFIED
	}
}

func (r approvalRow) toProto() *hubv1.ToolApproval {
	out := &hubv1.ToolApproval{
		Id:                    r.id.String(),
		WorkspaceId:           r.workspaceID.String(),
		SessionId:             r.sessionID.String(),
		MessageBlockId:        r.messageBlockID.String(),
		ToolId:                uuidPtrString(r.toolID),
		RequestedByDeviceId:   uuidPtrString(r.requestedByDeviceID),
		RequestedByUserId:     uuidPtrString(r.requestedByUserID),
		ToolName:              r.toolName,
		ArgumentsSnapshotJson: string(r.argumentsSnapshot),
		Status:                approvalStatusFromDB(r.status),
		DecidedByDeviceId:     uuidPtrString(r.decidedByDeviceID),
		DecidedByUserId:       uuidPtrString(r.decidedByUserID),
		CheckpointId:          uuidPtrString(r.checkpointID),
		ApprovalBatchId:       uuidPtrString(r.approvalBatchID),
		ExpiresAt:             timestamppb.New(r.expiresAt.UTC()),
		CreatedAt:             timestamppb.New(r.createdAt.UTC()),
	}
	if r.riskReason != nil {
		out.RiskReason = *r.riskReason
	}
	if len(r.modifiedArguments) > 0 {
		out.ModifiedArgumentsJson = string(r.modifiedArguments)
	}
	if r.decisionNote != nil {
		out.DecisionNote = *r.decisionNote
	}
	if r.expectedGitTreeSHA != nil {
		out.ExpectedGitTreeSha = *r.expectedGitTreeSHA
	}
	if r.expectedFencingToken != nil {
		out.ExpectedFencingToken = *r.expectedFencingToken
	}
	if r.decidedAt != nil {
		out.DecidedAt = timestamppb.New(r.decidedAt.UTC())
	}
	return out
}

func (r ChannelRecord) toProto() *authv1.NotificationChannel {
	out := &authv1.NotificationChannel{
		Id:          r.ID.String(),
		UserId:      r.UserID.String(),
		WorkspaceId: uuidPtrString(r.WorkspaceID),
		DeviceId:    uuidPtrString(r.DeviceID),
		ChannelType: r.ChannelType,
		Name:        r.Name,
		ConfigJson:  string(r.ConfigJSON),
		Config:      ChannelConfigFromJSON(r.ChannelType, r.ConfigJSON),
		SecretId:    uuidPtrString(r.SecretID),
		IsEnabled:   r.IsEnabled,
		CreatedAt:   timestamppb.New(r.CreatedAt.UTC()),
		UpdatedAt:   timestamppb.New(r.UpdatedAt.UTC()),
	}
	return out
}

// ChannelConfigToJSON converts a typed NotificationChannelConfig into canonical JSON,
// falling back to fallbackJSON when cfg is nil.
func ChannelConfigToJSON(ct authv1.NotificationChannelType, cfg *authv1.NotificationChannelConfig, fallbackJSON string) (string, error) {
	if cfg == nil || cfg.Config == nil {
		return fallbackJSON, nil
	}
	m := make(map[string]any)
	switch v := cfg.Config.(type) {
	case *authv1.NotificationChannelConfig_Webhook:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK {
			return "", errors.New("config.webhook does not match channel_type")
		}
		m["url"] = strings.TrimSpace(v.Webhook.GetUrl())
	case *authv1.NotificationChannelConfig_WebPush:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH {
			return "", errors.New("config.web_push does not match channel_type")
		}
		m["endpoint"] = strings.TrimSpace(v.WebPush.GetEndpoint())
		if k := v.WebPush.GetKeys(); k != nil {
			m["keys"] = map[string]string{
				"p256dh": strings.TrimSpace(k.GetP256Dh()),
				"auth":   strings.TrimSpace(k.GetAuth()),
			}
		}
	case *authv1.NotificationChannelConfig_Ntfy:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY {
			return "", errors.New("config.ntfy does not match channel_type")
		}
		setIfNonEmpty(m, "server_url", v.Ntfy.GetServerUrl())
		setIfNonEmpty(m, "topic", v.Ntfy.GetTopic())
		setIfNonEmpty(m, "url", v.Ntfy.GetUrl())
		setIfNonEmpty(m, "priority", v.Ntfy.GetPriority())
	case *authv1.NotificationChannelConfig_Bark:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK {
			return "", errors.New("config.bark does not match channel_type")
		}
		setIfNonEmpty(m, "server_url", v.Bark.GetServerUrl())
		setIfNonEmpty(m, "sound", v.Bark.GetSound())
		setIfNonEmpty(m, "group", v.Bark.GetGroup())
	case *authv1.NotificationChannelConfig_Telegram:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM {
			return "", errors.New("config.telegram does not match channel_type")
		}
		setIfNonEmpty(m, "chat_id", v.Telegram.GetChatId())
		setIfNonEmpty(m, "api_base_url", v.Telegram.GetApiBaseUrl())
	case *authv1.NotificationChannelConfig_Slack:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK {
			return "", errors.New("config.slack does not match channel_type")
		}
		setIfNonEmpty(m, "webhook_url", v.Slack.GetWebhookUrl())
		setIfNonEmpty(m, "channel", v.Slack.GetChannel())
	case *authv1.NotificationChannelConfig_Feishu:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU {
			return "", errors.New("config.feishu does not match channel_type")
		}
		setIfNonEmpty(m, "webhook_url", v.Feishu.GetWebhookUrl())
	case *authv1.NotificationChannelConfig_Wecom:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM {
			return "", errors.New("config.wecom does not match channel_type")
		}
		setIfNonEmpty(m, "webhook_url", v.Wecom.GetWebhookUrl())
	case *authv1.NotificationChannelConfig_Email:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL {
			return "", errors.New("config.email does not match channel_type")
		}
		setIfNonEmpty(m, "smtp_addr", v.Email.GetSmtpAddr())
		setIfNonEmpty(m, "from", v.Email.GetFrom())
		if len(v.Email.GetTo()) > 0 {
			m["to"] = v.Email.GetTo()
		}
		setIfNonEmpty(m, "username", v.Email.GetUsername())
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	return string(b), nil
}

// ChannelConfigFromJSON parses raw channel config JSON into its typed oneof representation.
func ChannelConfigFromJSON(ct authv1.NotificationChannelType, raw []byte) *authv1.NotificationChannelConfig {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return nil
	}
	str := func(k string) string {
		s, _ := obj[k].(string)
		return s
	}
	switch ct {
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Webhook{
			Webhook: &authv1.WebhookChannelConfig{Url: str("url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH:
		var keys *authv1.WebPushKeys
		if km, ok := obj["keys"].(map[string]any); ok {
			p256dh, _ := km["p256dh"].(string)
			auth, _ := km["auth"].(string)
			keys = &authv1.WebPushKeys{P256Dh: p256dh, Auth: auth}
		}
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_WebPush{
			WebPush: &authv1.WebPushChannelConfig{Endpoint: str("endpoint"), Keys: keys},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Ntfy{
			Ntfy: &authv1.NtfyChannelConfig{ServerUrl: str("server_url"), Topic: str("topic"), Url: str("url"), Priority: str("priority")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Bark{
			Bark: &authv1.BarkChannelConfig{ServerUrl: str("server_url"), Sound: str("sound"), Group: str("group")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Telegram{
			Telegram: &authv1.TelegramChannelConfig{ChatId: str("chat_id"), ApiBaseUrl: str("api_base_url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Slack{
			Slack: &authv1.SlackChannelConfig{WebhookUrl: str("webhook_url"), Channel: str("channel")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Feishu{
			Feishu: &authv1.FeishuChannelConfig{WebhookUrl: str("webhook_url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Wecom{
			Wecom: &authv1.WeComChannelConfig{WebhookUrl: str("webhook_url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL:
		var ec emailConfig
		if err := json.Unmarshal(raw, &ec); err != nil {
			return nil
		}
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Email{
			Email: &authv1.EmailChannelConfig{SmtpAddr: ec.SMTPAddr, From: ec.From, To: ec.To, Username: ec.Username},
		}}
	default:
		return nil
	}
}

func setIfNonEmpty(m map[string]any, key, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		m[key] = trimmed
	}
}

func protoToChannelRecord(pb *authv1.NotificationChannel) ChannelRecord {
	if pb == nil {
		return ChannelRecord{}
	}
	rec := ChannelRecord{
		ChannelType: pb.GetChannelType(),
		Name:        pb.GetName(),
		ConfigJSON:  json.RawMessage(pb.GetConfigJson()),
		IsEnabled:   pb.GetIsEnabled(),
	}
	if id, err := uuid.Parse(pb.GetId()); err == nil {
		rec.ID = id
	}
	if uid, err := uuid.Parse(pb.GetUserId()); err == nil {
		rec.UserID = uid
	}
	if wid, err := uuid.Parse(pb.GetWorkspaceId()); err == nil && wid != uuid.Nil {
		rec.WorkspaceID = &wid
	}
	if did, err := uuid.Parse(pb.GetDeviceId()); err == nil && did != uuid.Nil {
		rec.DeviceID = &did
	}
	if sid, err := uuid.Parse(pb.GetSecretId()); err == nil && sid != uuid.Nil {
		rec.SecretID = &sid
	}
	if pb.GetCreatedAt() != nil {
		rec.CreatedAt = pb.GetCreatedAt().AsTime()
	}
	if pb.GetUpdatedAt() != nil {
		rec.UpdatedAt = pb.GetUpdatedAt().AsTime()
	}
	return rec
}

// approvalDecisionLabel maps a persisted decision status onto the bounded
// metric label set documented in docs/ops/observability.md.
func approvalDecisionLabel(status string) string {
	switch status {
	case "approved", "modified_approved":
		return "approved"
	case "rejected":
		return "rejected"
	case "expired":
		return "expired"
	case "cancelled":
		return "cancelled"
	default:
		return "other"
	}
}

func decisionToDBStatus(d hubv1.ApprovalDecision) (string, error) {
	switch d {
	case hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED:
		return "approved", nil
	case hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED:
		return "modified_approved", nil
	case hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED:
		return "rejected", nil
	default:
		return "", errors.New("decision must be APPROVED, MODIFIED_APPROVED, or REJECTED")
	}
}

func approvalStatusFromDB(s string) hubv1.ApprovalStatus {
	switch s {
	case "pending":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING
	case "approved":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED
	case "modified_approved":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED
	case "rejected":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED
	case "expired":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_EXPIRED
	case "cancelled":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_CANCELLED
	default:
		return hubv1.ApprovalStatus_APPROVAL_STATUS_UNSPECIFIED
	}
}

func channelTypeToDB(ct authv1.NotificationChannelType) (string, error) {
	switch ct {
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH:
		return "web_push", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		return "webhook", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY:
		return "ntfy", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK:
		return "bark", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM:
		return "telegram", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
		return "slack", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:
		return "feishu", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:
		return "wecom", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL:
		return "email", nil
	default:
		return "", errors.New("unsupported channel_type")
	}
}

func channelTypeFromDB(s string) authv1.NotificationChannelType {
	switch s {
	case "web_push":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH
	case "webhook":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	case "ntfy":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY
	case "bark":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK
	case "telegram":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM
	case "slack":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case "feishu":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU
	case "wecom":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM
	case "email":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	default:
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED
	}
}

func validateChannelConfig(ct authv1.NotificationChannelType, obj map[string]any) error {
	for _, urlKey := range []string{"url", "endpoint", "webhook_url", "server_url", "api_base_url"} {
		if raw, ok := obj[urlKey]; ok {
			s, isStr := raw.(string)
			if !isStr {
				return fmt.Errorf("config.%s must be a string", urlKey)
			}
			if strings.TrimSpace(s) != "" {
				if _, err := validateHTTPURL(s); err != nil {
					return fmt.Errorf("config.%s: %w", urlKey, err)
				}
			}
		}
	}
	switch ct {
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		if u, _ := obj["url"].(string); strings.TrimSpace(u) == "" {
			return errors.New("webhook config requires non-empty url")
		}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH:
		if u, _ := obj["endpoint"].(string); strings.TrimSpace(u) == "" {
			return errors.New("web_push config requires non-empty endpoint")
		}
		if raw, ok := obj["keys"]; ok && raw != nil {
			keys, isObj := raw.(map[string]any)
			if !isObj {
				return errors.New("web_push config.keys must be an object")
			}
			p256dh, _ := keys["p256dh"].(string)
			auth, _ := keys["auth"].(string)
			p256dh = strings.TrimSpace(p256dh)
			auth = strings.TrimSpace(auth)
			if p256dh == "" || auth == "" {
				return errors.New("web_push config.keys requires p256dh and auth")
			}
			pub, err := decodeBase64Flexible(p256dh)
			if err != nil || len(pub) != 65 || pub[0] != 0x04 {
				return errors.New("web_push keys.p256dh must be a base64 uncompressed P-256 point")
			}
			secret, err := decodeBase64Flexible(auth)
			if err != nil || len(secret) != 16 {
				return errors.New("web_push keys.auth must be base64 encoding of 16 bytes")
			}
		}
	}
	return nil
}

func isTerminalSessionStatus(status string) bool {
	switch status {
	case "completed", "failed", "aborted", "archived":
		return true
	default:
		return false
	}
}

func parseNonNilUUID(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, fmt.Errorf("invalid %s", field)
	}
	return id, nil
}

func uuidPtrString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func newUUIDv7() uuid.UUID {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.New()
	}
	return id
}

func hashStrings(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func encodePageCursor(createdAt time.Time, id uuid.UUID) string {
	raw := createdAt.UTC().Format(time.RFC3339Nano) + "|" + id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodePageCursor(token string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token")
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token format")
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token timestamp")
	}
	id, err := uuid.Parse(parts[1])
	if err != nil || id == uuid.Nil {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token id")
	}
	return ts, id, nil
}

func approvalBindingFromBlockPayload(payload []byte) (string, []byte, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return "", nil, errors.New("empty tool_use payload")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil {
		return "", nil, errors.New("tool_use payload is not a JSON object")
	}
	var toolName string
	for _, key := range []string{"tool_name", "name"} {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
			continue
		}
		toolName = strings.TrimSpace(value)
		break
	}
	if toolName == "" {
		return "", nil, errors.New("tool_use payload has no tool_name")
	}
	var args []byte
	for _, key := range []string{"arguments", "input"} {
		if raw, ok := obj[key]; ok && len(bytes.TrimSpace(raw)) > 0 {
			args = raw
			break
		}
	}
	if len(args) == 0 {
		args = payload
	}
	var check any
	if err := json.Unmarshal(args, &check); err != nil {
		return "", nil, errors.New("tool_use arguments are not valid JSON")
	}
	return toolName, args, nil
}

func redactedCanonicalJSON(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("invalid JSON")
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON(trimmed)
	if len(bytes.TrimSpace(redacted)) == 0 {
		redacted = trimmed
	}
	return protocol.CanonicalizeJSON(redacted)
}

func mapPGToConnectError(err error) error {
	if err == nil {
		return nil
	}
	var cErr *connect.Error
	if errors.As(err, &cErr) {
		return cErr
	}
	if errors.Is(err, db.ErrMissingPrincipal) {
		return connect.NewError(connect.CodeUnauthenticated, err)
	}
	if errors.Is(err, db.ErrMissingWorkspaceID) || errors.Is(err, db.ErrNilUUID) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, vault.ErrPermissionDenied) {
		return connect.NewError(connect.CodePermissionDenied, err)
	}
	if errors.Is(err, vault.ErrSecretNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501": // insufficient_privilege / RLS violation
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy"))
		case "23505": // unique_violation
			return connect.NewError(connect.CodeAlreadyExists, errors.New("resource already exists"))
		case "23503": // foreign_key_violation
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid scope or foreign key reference: %s", pgErr.ConstraintName))
		case "23514": // check_violation
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("constraint violation: %s", pgErr.Message))
		case "25006": // read_only_sql_transaction
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("write attempted in read-only transaction"))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}
