package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var _ a2av1connect.DelegationServiceHandler = (*DelegationService)(nil)

const (
	defaultDelegationTimeoutSeconds int32 = 600
	maxDelegationTimeoutSeconds     int32 = 86400
	delegationLeaseSeconds          int32 = 60
)

// DelegationService implements the Hub side of the A2A DelegationService.
type DelegationService struct {
	pool               *pgxpool.Pool
	issuer             TicketIssuer
	now                func() time.Time
	scopeExtractor     ScopeExtractor
	principalExtractor PrincipalExtractor
	leaseSeconds       int32
	ticketTTL          time.Duration
}

// DelegationServiceOption configures DelegationService.
type DelegationServiceOption func(*DelegationService)

// WithDelegationClock overrides time.Now (deterministic tests).
func WithDelegationClock(now func() time.Time) DelegationServiceOption {
	return func(s *DelegationService) {
		if now != nil {
			s.now = now
		}
	}
}

// WithDelegationScopeExtractor overrides how db.Scope is extracted from ctx.
func WithDelegationScopeExtractor(fn ScopeExtractor) DelegationServiceOption {
	return func(s *DelegationService) {
		if fn != nil {
			s.scopeExtractor = fn
		}
	}
}

// WithDelegationPrincipalExtractor overrides how auth.Principal is extracted.
func WithDelegationPrincipalExtractor(fn PrincipalExtractor) DelegationServiceOption {
	return func(s *DelegationService) {
		if fn != nil {
			s.principalExtractor = fn
		}
	}
}

// WithDelegationLeaseSeconds overrides the delegation lease duration (default 60s).
func WithDelegationLeaseSeconds(seconds int32) DelegationServiceOption {
	return func(s *DelegationService) {
		if seconds >= 1 && seconds <= 3600 {
			s.leaseSeconds = seconds
		}
	}
}

// WithDelegationTicketTTL overrides the Delegation Ticket lifetime.
func WithDelegationTicketTTL(ttl time.Duration) DelegationServiceOption {
	return func(s *DelegationService) {
		if ttl > 0 {
			s.ticketTTL = ttl
		}
	}
}

// NewDelegationService constructs a Hub-side delegation service.
func NewDelegationService(pool *pgxpool.Pool, issuer TicketIssuer, opts ...DelegationServiceOption) (*DelegationService, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	// A nil issuer is valid: A2A ticket issuance is disabled until the operator
	// configures AGENT_MESH_A2A_TICKET_KEY. Every ticket RPC then fails closed
	// with FailedPrecondition instead of falling back to another signing key.
	s := &DelegationService{
		pool:               pool,
		issuer:             issuer,
		now:                time.Now,
		scopeExtractor:     ScopeFromContext,
		principalExtractor: nil,
		leaseSeconds:       delegationLeaseSeconds,
		ticketTTL:          DefaultDelegationTicketTTL,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// TicketIssuer returns the configured ticket issuer (exposed for node wiring).
func (s *DelegationService) TicketIssuer() TicketIssuer { return s.issuer }

// IssueTicket reserves budget, creates an agent_delegations row and issues a
// short-lived Delegation Ticket JWT.
func (s *DelegationService) IssueTicket(
	ctx context.Context,
	req *connect.Request[a2av1.IssueTicketRequest],
) (*connect.Response[a2av1.IssueTicketResponse], error) {
	msg := req.Msg
	if s.issuer == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrDelegationTicketDisabled)
	}
	scope, err := s.resolveScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}

	var resp *a2av1.IssueTicketResponse
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		respMsg := &a2av1.IssueTicketResponse{}
		if idemKey != "" {
			replayed, err := idempotency.Acquire(ctx, tx, *scope.WorkspaceID, idemKey, "a2a:issue_ticket", msg, respMsg, s.now(), idempotency.DefaultTTL)
			if err != nil {
				return err
			}
			if replayed {
				resp = respMsg
				return nil
			}
		}
		out, err := s.issueTicketTx(ctx, tx, scope, msg)
		if err != nil {
			return err
		}
		resp = out
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, *scope.WorkspaceID, idemKey, out)
		}
		return nil
	})
	if txErr != nil {
		return nil, mapDelegationError(txErr)
	}
	return connect.NewResponse(resp), nil
}

func (s *DelegationService) issueTicketTx(
	ctx context.Context,
	tx pgx.Tx,
	scope db.Scope,
	msg *a2av1.IssueTicketRequest,
) (*a2av1.IssueTicketResponse, error) {
	workspaceID := *scope.WorkspaceID
	parentSessionID, err := requireUUID(msg.GetParentSessionId(), "parent_session_id")
	if err != nil {
		return nil, err
	}
	targetAgentID, err := requireUUID(msg.GetTargetAgentId(), "target_agent_id")
	if err != nil {
		return nil, err
	}
	targetDeviceID, err := requireUUID(msg.GetTargetDeviceId(), "target_device_id")
	if err != nil {
		return nil, err
	}
	targetEndpointID, err := parseOptionalUUID(msg.GetTargetEndpointId(), "target_endpoint_id")
	if err != nil {
		return nil, err
	}

	amount, err := protocol.ParseUSD(strings.TrimSpace(msg.GetBudgetLimitUsd()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid budget_limit_usd: %w", err))
	}
	if amount <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("budget_limit_usd must be positive"))
	}

	q := db.New(tx)
	parent, err := q.DelegationGetParentSession(ctx, uuidToPG(parentSessionID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
		}
		return nil, err
	}
	if pgToUUID(parent.WorkspaceID) != workspaceID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("parent session belongs to another workspace"))
	}
	if isTerminalSessionStatus(parent.Status) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrDelegationTerminal)
	}

	parentDepth := int(parent.SessionDepth)
	depth := int(msg.GetDelegationDepth())
	if depth == 0 {
		depth = parentDepth + 1
	}
	if err := ValidateDelegationDepth(depth); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if depth != parentDepth+1 {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("delegation_depth %d inconsistent with parent session depth %d", depth, parentDepth))
	}

	canonical, err := CanonicalCallChain(parentSessionID, pgSliceToUUID(parent.CallChain))
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	claimed, err := parseCallChain(msg.GetCallChain())
	if err != nil {
		return nil, err
	}
	if err := ValidateCallChain(parentSessionID, claimed); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if !ClaimedCallChainMatches(claimed, canonical) {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrDelegationCallChainCycle)
	}

	agent, err := q.DelegationGetAgent(ctx, uuidToPG(targetAgentID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("target agent not found"))
		}
		return nil, err
	}
	if agentWS := pgToUUID(agent.WorkspaceID); agentWS != uuid.Nil && agentWS != workspaceID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("target agent belongs to another workspace"))
	}

	device, err := q.DelegationGetDevice(ctx, uuidToPG(targetDeviceID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("target device not found"))
		}
		return nil, err
	}
	if device.Status == "revoked" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("target device is revoked"))
	}

	dw, err := q.DelegationGetDeviceWorkspace(ctx, db.DelegationGetDeviceWorkspaceParams{
		DeviceID:    uuidToPG(targetDeviceID),
		WorkspaceID: uuidToPG(workspaceID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationNoExecuteAccess)
		}
		return nil, err
	}
	if dw.AccessMode != "execute" {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationNoExecuteAccess)
	}

	active, err := q.DelegationCountActiveForDevice(ctx, uuidToPG(targetDeviceID))
	if err != nil {
		return nil, err
	}
	if active >= int64(device.MaxConcurrentSessions) {
		return nil, connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("%w: %d/%d", ErrDelegationConcurrencyLimit, active, device.MaxConcurrentSessions))
	}

	sourceDeviceID := pgToUUID(parent.DeviceID)
	if sourceDeviceID == uuid.Nil && scope.DeviceID != nil {
		sourceDeviceID = *scope.DeviceID
	}
	if sourceDeviceID == uuid.Nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("source device is required for delegation"))
	}

	var reserved bool
	var reservedBudget pgtype.Numeric
	var reserveReason string
	if err := tx.QueryRow(ctx, `
		SELECT reserved, reserved_budget_usd, reason
		FROM session_budget_reserve($1::uuid, $2::numeric)`,
		parentSessionID, amount.ToPGNumeric(),
	).Scan(&reserved, &reservedBudget, &reserveReason); err != nil {
		return nil, err
	}
	if !reserved {
		return nil, connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("%w: %s", ErrDelegationBudgetReserve, reserveReason))
	}
	reservedUSD, err := protocol.FromPGNumeric(reservedBudget)
	if err != nil {
		return nil, fmt.Errorf("decode reserved budget: %w", err)
	}

	mode, err := NormalizeCollaborationMode(collaborationModeString(msg.GetCollaborationMode()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	timeout := msg.GetTimeoutSeconds()
	if timeout <= 0 {
		timeout = defaultDelegationTimeoutSeconds
	}
	if timeout > maxDelegationTimeoutSeconds {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("timeout_seconds exceeds %d", maxDelegationTimeoutSeconds))
	}

	now := s.now().UTC()
	delegationID := newUUIDv7()
	ticketJTI := newUUIDv7()
	deadline := now.Add(time.Duration(timeout) * time.Second)

	// The ticket must stay valid for the whole delegation so heartbeats past the
	// default short TTL do not fail; it is still bounded by the deadline.
	ttl := s.ticketTTL
	if cover := time.Duration(timeout)*time.Second + time.Minute; cover > ttl {
		ttl = cover
	}
	if remaining := deadline.Sub(now) + time.Minute; remaining > 0 && remaining < ttl {
		ttl = remaining
	}
	if ttl <= 0 {
		ttl = time.Second
	}

	claims := DelegationTicketClaims{
		RegisteredClaims: jwtRegisteredClaims(delegationID, ticketJTI),
		WorkspaceID:      workspaceID.String(),
		DelegationID:     delegationID.String(),
		ParentSessionID:  parentSessionID.String(),
		SourceDeviceID:   sourceDeviceID.String(),
		TargetDeviceID:   targetDeviceID.String(),
		TargetAgentID:    targetAgentID.String(),
		BudgetLimitUSD:   amount.String(),
		CallChain:        uuidStrings(canonical),
		DelegationDepth:  int32(depth),
	}
	ticket, ticketExpires, err := s.issuer.Issue(claims, ttl)
	if err != nil {
		return nil, err
	}

	inputPayload, err := normalizeAndRedactJSON(msg.GetInputPayloadJson(), "input_payload_json")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	defaultMaxAttempts := int16(1)
	created, err := q.DelegationCreate(ctx, db.DelegationCreateParams{
		ID:                    uuidToPG(delegationID),
		WorkspaceID:           uuidToPG(workspaceID),
		ParentSessionID:       uuidToPG(parentSessionID),
		ChildSessionID:        pgtype.UUID{},
		TriggerBlockID:        pgtype.UUID{},
		SourceAgentID:         parent.AgentID,
		SourceDeviceID:        uuidToPG(sourceDeviceID),
		TargetAgentID:         uuidToPG(targetAgentID),
		TargetDeviceID:        uuidToPG(targetDeviceID),
		TargetEndpointID:      uuidPtrToPG(targetEndpointID),
		CollaborationMode:     mode,
		DelegationDepth:       int16(depth),
		CallChain:             uuidSliceToPG(canonical),
		BudgetLimitUsd:        amount.ToPGNumeric(),
		ReservedBudgetUsd:     amount.ToPGNumeric(),
		GitSyncRef:            nil,
		GitPatchAttachmentID:  pgtype.UUID{},
		GitBundleAttachmentID: pgtype.UUID{},
		BaseCommitSha:         optionalString(msg.GetBaseCommitSha()),
		InputPayload:          inputPayload,
		OutputPayload:         []byte("{}"),
		Status:                "dispatched",
		TimeoutSeconds:        timeout,
		DispatchedAt:          pgtype.Timestamptz{Time: now, Valid: true},
		DeadlineAt:            pgtype.Timestamptz{Time: deadline, Valid: true},
		TicketJti:             uuidToPG(ticketJTI),
		TicketExpiresAt:       pgtype.Timestamptz{Time: ticketExpires, Valid: true},
		MaxAttempts:           &defaultMaxAttempts,
		NextRetryAt:           pgtype.Timestamptz{},
		MergeStatus:           "none",
	})
	if err != nil {
		return nil, err
	}

	return &a2av1.IssueTicketResponse{
		DelegationId:      created.ID.String(),
		Ticket:            ticket,
		TicketJti:         pgToUUID(created.TicketJti).String(),
		TicketExpiresAt:   timestamppb.New(ticketExpires),
		DeadlineAt:        timestamppb.New(deadline),
		ReservedBudgetUsd: reservedUSD.String(),
		Status:            delegationStatusToProto(created.Status),
		DelegationDepth:   int32(created.DelegationDepth),
		CallChain:         uuidStrings(canonical),
	}, nil
}

// Heartbeat verifies the ticket, claims the delegation on the first call and
// renews the lease through delegation_lease_heartbeat.
func (s *DelegationService) Heartbeat(
	ctx context.Context,
	req *connect.Request[a2av1.HeartbeatRequest],
) (*connect.Response[a2av1.HeartbeatResponse], error) {
	msg := req.Msg
	delegationID, err := requireUUID(msg.GetDelegationId(), "delegation_id")
	if err != nil {
		return nil, err
	}
	claims, err := s.verifyTicket(msg.GetTicket(), msg.GetWorkspaceId(), delegationID)
	if err != nil {
		return nil, err
	}
	if claims.WorkspaceID != msg.GetWorkspaceId() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	scope, err := s.resolveScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	claimToken, err := parseOptionalUUID(msg.GetClaimToken(), "claim_token")
	if err != nil {
		return nil, err
	}
	leaseOwner := strings.TrimSpace(msg.GetLeaseOwnerId())
	leaseSeconds := msg.GetLeaseSeconds()
	if leaseSeconds == 0 {
		leaseSeconds = s.leaseSeconds
	}
	if leaseSeconds < 1 || leaseSeconds > 3600 {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("lease_seconds must be between 1 and 3600"))
	}

	var resp *a2av1.HeartbeatResponse
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		current, err := q.DelegationGetForUpdate(ctx, uuidToPG(delegationID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
			}
			return err
		}
		if err := verifyDelegationTicketBinding(claims, current.TicketJti, current.TargetDeviceID); err != nil {
			return err
		}
		if isTerminalDelegationStatus(current.Status) {
			resp = &a2av1.HeartbeatResponse{
				Renewed: false,
				Reason:  "delegation_not_active",
				Status:  delegationStatusToProto(current.Status),
			}
			return nil
		}

		// First heartbeat doubles as the claim when the node has not claimed yet.
		if !current.ClaimToken.Valid {
			if current.DeadlineAt.Valid && !current.DeadlineAt.Time.After(s.now().UTC()) {
				resp = &a2av1.HeartbeatResponse{
					Renewed: false,
					Reason:  "deadline_exceeded",
					Status:  delegationStatusToProto(current.Status),
				}
				return nil
			}
			if claimToken == nil {
				id := uuid.New()
				claimToken = &id
			}
			if leaseOwner == "" {
				leaseOwner = claims.TargetDeviceID
			}
			claimed, err := q.DelegationClaim(ctx, db.DelegationClaimParams{
				ID:           uuidToPG(delegationID),
				ClaimToken:   uuidToPG(*claimToken),
				LeaseOwnerID: leaseOwner,
				LeaseSeconds: leaseSeconds,
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					resp = &a2av1.HeartbeatResponse{Renewed: false, Reason: "delegation_not_claimable", Status: delegationStatusToProto(current.Status)}
					return nil
				}
				return err
			}
			resp = &a2av1.HeartbeatResponse{
				Renewed:        true,
				LeaseExpiresAt: timestamppb.New(claimed.LeaseExpiresAt.Time),
				Reason:         "claimed",
				Status:         delegationStatusToProto(claimed.Status),
				ClaimToken:     claimToken.String(),
			}
			return nil
		}

		if claimToken == nil || *claimToken != pgToUUID(current.ClaimToken) {
			return connect.NewError(connect.CodePermissionDenied, errors.New("claim_token mismatch"))
		}
		if leaseOwner == "" {
			leaseOwner = claims.TargetDeviceID
		}

		var renewed bool
		var expiresAt pgtype.Timestamptz
		var reason string
		if err := tx.QueryRow(ctx, `
			SELECT renewed, lease_expires_at, reason
			FROM delegation_lease_heartbeat($1::uuid, $2::uuid, $3::text, $4::integer)`,
			delegationID, *claimToken, leaseOwner, leaseSeconds,
		).Scan(&renewed, &expiresAt, &reason); err != nil {
			return err
		}
		status := delegationStatusToProto(current.Status)
		resp = &a2av1.HeartbeatResponse{
			Renewed:    renewed,
			Reason:     reason,
			Status:     status,
			ClaimToken: claimToken.String(),
		}
		if expiresAt.Valid {
			resp.LeaseExpiresAt = timestamppb.New(expiresAt.Time)
		}
		return nil
	})
	if txErr != nil {
		return nil, mapDelegationError(txErr)
	}
	return connect.NewResponse(resp), nil
}

// Cancel cancels a delegation (and optionally descendants) and releases the
// reserved budget back to the parent session(s).
func (s *DelegationService) Cancel(
	ctx context.Context,
	req *connect.Request[a2av1.CancelRequest],
) (*connect.Response[a2av1.CancelResponse], error) {
	msg := req.Msg
	delegationID, err := requireUUID(msg.GetDelegationId(), "delegation_id")
	if err != nil {
		return nil, err
	}
	claims, err := s.verifyTicket(msg.GetTicket(), msg.GetWorkspaceId(), delegationID)
	if err != nil {
		return nil, err
	}
	if claims.WorkspaceID != msg.GetWorkspaceId() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	scope, err := s.resolveScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *a2av1.CancelResponse
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		rows, err := q.DelegationListCancelChain(ctx, db.DelegationListCancelChainParams{
			DelegationID: uuidToPG(delegationID),
			Propagate:    msg.GetPropagate(),
		})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
		}

		ids := make([]uuid.UUID, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, pgToUUID(row.ID))
		}
		// Lock every cancellation target in a deterministic order before
		// deciding how much budget to release. Without this, two concurrent
		// cancels can both observe a non-terminal row and release its reserved
		// budget twice.
		locked, err := lockDelegationsForCancel(ctx, tx, ids)
		if err != nil {
			return err
		}
		releaseAmounts := make(map[uuid.UUID]protocol.USDAmount)
		primarySeen := false
		for _, row := range locked {
			if row.ID == delegationID {
				primarySeen = true
				if err := verifyDelegationTicketBinding(claims, row.TicketJti, row.TargetDeviceID); err != nil {
					return err
				}
			}
			// Reserve-bearing rows are released regardless of status: a
			// completed delegation whose return merge was conflict/pending
			// still holds its reservation until it is resolved or cancelled.
			parentID := row.ParentSessionID
			if parentID == uuid.Nil || !row.ReservedBudgetUsd.Valid {
				continue
			}
			amt, err := protocol.FromPGNumeric(row.ReservedBudgetUsd)
			if err != nil || amt <= 0 {
				continue
			}
			sum, err := protocol.CheckedAdd(releaseAmounts[parentID], amt)
			if err != nil {
				return err
			}
			releaseAmounts[parentID] = sum
		}
		if !primarySeen {
			return connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
		}

		cancelled, err := q.DelegationCancelByIDs(ctx, uuidSliceToPG(ids))
		if err != nil {
			return err
		}
		// Cancel completed delegations that still hold a conflict/pending
		// reservation, and zero every released reservation in the same tx so a
		// concurrent or repeated Cancel cannot release it twice.
		heldRows, err := tx.Query(ctx, `
			UPDATE agent_delegations
			SET status              = 'cancelled',
			    completed_at        = COALESCE(completed_at, now()),
			    reserved_budget_usd = 0,
			    updated_at          = now()
			WHERE id = ANY($1::uuid[])
			  AND status = 'completed'
			  AND reserved_budget_usd > 0
			RETURNING id`, uuidSliceToPG(ids))
		if err != nil {
			return err
		}
		heldIDs := make([]pgtype.UUID, 0, len(ids))
		for heldRows.Next() {
			var id pgtype.UUID
			if err := heldRows.Scan(&id); err != nil {
				heldRows.Close()
				return err
			}
			heldIDs = append(heldIDs, id)
		}
		if err := heldRows.Err(); err != nil {
			heldRows.Close()
			return err
		}
		heldRows.Close()
		if _, err := tx.Exec(ctx, `
			UPDATE agent_delegations
			SET reserved_budget_usd = 0, updated_at = now()
			WHERE id = ANY($1::uuid[]) AND reserved_budget_usd > 0`,
			uuidSliceToPG(ids)); err != nil {
			return err
		}
		cancelled = append(cancelled, heldIDs...)

		var releasedTotal protocol.USDAmount
		for parentID, amt := range releaseAmounts {
			var released bool
			if err := tx.QueryRow(ctx, `
				SELECT released FROM session_budget_release($1::uuid, $2::numeric, $3::numeric)`,
				parentID, amt.ToPGNumeric(), protocol.USDAmount(0).ToPGNumeric(),
			).Scan(&released); err != nil {
				return err
			}
			sum, err := protocol.CheckedAdd(releasedTotal, amt)
			if err != nil {
				return err
			}
			releasedTotal = sum
		}

		cancelledIDs := make([]string, 0, len(cancelled))
		for _, id := range cancelled {
			cancelledIDs = append(cancelledIDs, pgToUUID(id).String())
		}
		resp = &a2av1.CancelResponse{
			Cancelled:              len(cancelledIDs) > 0,
			CancelledCount:         int32(len(cancelledIDs)),
			CancelledDelegationIds: cancelledIDs,
			ReleasedBudgetUsd:      releasedTotal.String(),
			Reason:                 msg.GetReason(),
		}
		return nil
	})
	if txErr != nil {
		return nil, mapDelegationError(txErr)
	}
	return connect.NewResponse(resp), nil
}

// Converge runs lifecycle convergence in system mode and returns updated rows.
func (s *DelegationService) Converge(
	_ context.Context,
	_ *connect.Request[a2av1.ConvergeRequest],
) (*connect.Response[a2av1.ConvergeResponse], error) {
	return nil, connect.NewError(connect.CodePermissionDenied, errors.New("converge is internal; call ConvergeLifecycle"))
}

// DelegationConvergence is one row produced by delegation_lifecycle_converge.
type DelegationConvergence struct {
	DelegationID   uuid.UUID
	NewStatus      string
	ReleasedBudget protocol.USDAmount
}

// ConvergeLifecycle executes delegation_lifecycle_converge under a system tx.
func (s *DelegationService) ConvergeLifecycle(ctx context.Context, limit int32) ([]DelegationConvergence, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []DelegationConvergence
	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT delegation_id, new_status, released_budget
			FROM delegation_lifecycle_converge($1::integer)`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				id       pgtype.UUID
				status   string
				released pgtype.Numeric
			)
			if err := rows.Scan(&id, &status, &released); err != nil {
				return err
			}
			amt, err := protocol.FromPGNumeric(released)
			if err != nil {
				return err
			}
			out = append(out, DelegationConvergence{
				DelegationID:   pgToUUID(id),
				NewStatus:      status,
				ReleasedBudget: amt,
			})
		}
		return rows.Err()
	})
	if txErr != nil {
		return nil, txErr
	}
	return out, nil
}

// SubmitTask and FetchReturnArtifact are node-facing RPCs.
func (s *DelegationService) SubmitTask(context.Context, *connect.Request[a2av1.SubmitTaskRequest]) (*connect.Response[a2av1.SubmitTaskResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("submit_task is handled by agent nodes"))
}

func (s *DelegationService) FetchReturnArtifact(context.Context, *connect.Request[a2av1.FetchReturnArtifactRequest]) (*connect.Response[a2av1.FetchReturnArtifactResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("fetch_return_artifact is handled by agent nodes"))
}

// ReturnArtifactParams registers the B -> A return state on a delegation.
type ReturnArtifactParams struct {
	WorkspaceID             uuid.UUID
	DelegationID            uuid.UUID
	Status                  string
	MergeStatus             string
	ReturnCommitSHA         string
	ReturnPatchAttachmentID *uuid.UUID
	ReturnGitSyncRef        string
	// OutputPayload replaces the stored output only when non-nil.
	OutputPayload []byte
	// CaseCollision forces merge_status='conflict' without overwriting.
	CaseCollision bool
	// NormalizedLF is recorded as return normalization metadata.
	NormalizedLF bool
	// CaseCollisions lists paths that differ only by case; any entry forces
	// merge_status='conflict' and keeps the reservation until resolved.
	CaseCollisions []string
}

type returnArtifactOutcome struct {
	row      db.AgentDelegation
	released protocol.USDAmount
	settled  bool
}

// RegisterReturnArtifact records the B -> A return state after verifying the
// Delegation Ticket and binding it to the locked delegation row. A merged
// result releases the reserved budget exactly once; conflict/pending results
// keep the reservation until resolved or cancelled.
func (s *DelegationService) RegisterReturnArtifact(
	ctx context.Context,
	req *connect.Request[a2av1.RegisterReturnArtifactRequest],
) (*connect.Response[a2av1.RegisterReturnArtifactResponse], error) {
	msg := req.Msg
	delegationID, err := requireUUID(msg.GetDelegationId(), "delegation_id")
	if err != nil {
		return nil, err
	}
	claims, err := s.verifyTicket(msg.GetTicket(), msg.GetWorkspaceId(), delegationID)
	if err != nil {
		return nil, err
	}
	if claims.WorkspaceID != msg.GetWorkspaceId() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	scope, err := s.resolveScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	mergeStatus, err := mergeStatusFromProto(msg.GetMergeStatus())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	commitSHA := strings.TrimSpace(msg.GetReturnCommitSha())
	if commitSHA != "" {
		if err := validateCommitSHA(commitSHA); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	attachmentID, err := parseOptionalUUID(msg.GetReturnPatchAttachmentId(), "return_patch_attachment_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}
	caseCollisions := normalizeCaseCollisions(msg.GetCaseCollisions())

	params := ReturnArtifactParams{
		WorkspaceID:             *scope.WorkspaceID,
		DelegationID:            delegationID,
		Status:                  "completed",
		MergeStatus:             mergeStatus,
		ReturnCommitSHA:         commitSHA,
		ReturnPatchAttachmentID: attachmentID,
		NormalizedLF:            msg.GetNormalizedLf(),
		CaseCollisions:          caseCollisions,
		CaseCollision:           len(caseCollisions) > 0,
	}

	var resp *a2av1.RegisterReturnArtifactResponse
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		respMsg := &a2av1.RegisterReturnArtifactResponse{}
		if idemKey != "" {
			// The ticket authenticates the call but is not part of the request
			// identity, so a refreshed ticket can replay the same operation.
			idemReq, ok := proto.Clone(msg).(*a2av1.RegisterReturnArtifactRequest)
			if !ok {
				return errors.New("orchestrator: clone register return request")
			}
			idemReq.Ticket = ""
			replayed, err := idempotency.Acquire(ctx, tx, *scope.WorkspaceID, idemKey,
				"a2a:register_return_artifact", idemReq, respMsg, s.now(), idempotency.DefaultTTL)
			if err != nil {
				return err
			}
			if replayed {
				resp = respMsg
				return nil
			}
		}
		out, err := s.registerReturnArtifactTx(ctx, tx, scope, claims, params)
		if err != nil {
			return err
		}
		respMsg = returnArtifactResponse(out)
		if idemKey != "" {
			if err := idempotency.Complete(ctx, tx, *scope.WorkspaceID, idemKey, respMsg); err != nil {
				return err
			}
		}
		resp = respMsg
		return nil
	})
	if txErr != nil {
		return nil, mapDelegationError(txErr)
	}
	return connect.NewResponse(resp), nil
}

// registerReturnArtifactTx locks the delegation row, validates ticket binding
// and attachment ownership, records the return state and settles the reserved
// budget at most once.
func (s *DelegationService) registerReturnArtifactTx(
	ctx context.Context,
	tx pgx.Tx,
	scope db.Scope,
	claims *DelegationTicketClaims,
	params ReturnArtifactParams,
) (*returnArtifactOutcome, error) {
	if params.WorkspaceID == uuid.Nil || params.DelegationID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("workspace_id and delegation_id are required"))
	}
	if scope.WorkspaceID == nil || *scope.WorkspaceID != params.WorkspaceID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("scope workspace mismatch"))
	}
	status, err := normalizeDelegationStatus(params.Status)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	mergeStatus, err := normalizeMergeStatus(params.MergeStatus)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if params.CaseCollision || len(params.CaseCollisions) > 0 {
		mergeStatus = "conflict"
	}

	q := db.New(tx)
	current, err := q.DelegationGetForUpdate(ctx, uuidToPG(params.DelegationID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
		}
		return nil, err
	}
	if pgToUUID(current.WorkspaceID) != params.WorkspaceID {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	if err := verifyDelegationTicketBinding(claims, current.TicketJti, current.TargetDeviceID); err != nil {
		return nil, err
	}
	if isTerminalDelegationStatus(current.Status) && current.Status != "completed" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrDelegationTerminal)
	}
	// A merged result is immutable: subsequent retries must not downgrade the
	// artifact to conflict. Settle only a leftover reservation (e.g. legacy
	// rows); a normal retry releases nothing because the hold is already zero.
	if current.Status == "completed" && current.MergeStatus == "applied" {
		released, err := settleDelegationReservation(ctx, tx, current)
		if err != nil {
			return nil, err
		}
		current.ReservedBudgetUsd = protocol.USDAmount(0).ToPGNumeric()
		return &returnArtifactOutcome{row: current, released: released, settled: true}, nil
	}

	if params.ReturnPatchAttachmentID != nil {
		var exists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM attachments WHERE id = $1 AND workspace_id = $2)`,
			*params.ReturnPatchAttachmentID, params.WorkspaceID,
		).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("return patch attachment not found in workspace"))
		}
	}

	row, err := q.DelegationRegisterReturn(ctx, db.DelegationRegisterReturnParams{
		ReturnCommitSha:         optionalString(strings.TrimSpace(params.ReturnCommitSHA)),
		ReturnPatchAttachmentID: uuidPtrToPG(params.ReturnPatchAttachmentID),
		ReturnGitSyncRef:        optionalString(params.ReturnGitSyncRef),
		MergeStatus:             mergeStatus,
		OutputPayload:           params.OutputPayload,
		Status:                  status,
		ID:                      uuidToPG(params.DelegationID),
		WorkspaceID:             uuidToPG(params.WorkspaceID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
		}
		return nil, err
	}

	out := &returnArtifactOutcome{row: row}
	// Failure and successful merge both end the delegation's budget hold. A
	// conflict or pending merge keeps it reserved for resolution/cancellation.
	if status == "failed" || (status == "completed" && mergeStatus != "conflict" && mergeStatus != "pending") {
		released, err := settleDelegationReservation(ctx, tx, current)
		if err != nil {
			return nil, err
		}
		out.released = released
		out.settled = true
		if released > 0 {
			out.row.ReservedBudgetUsd = protocol.USDAmount(0).ToPGNumeric()
		}
	}

	if params.NormalizedLF || len(params.CaseCollisions) > 0 {
		meta, err := json.Marshal(map[string]any{
			"normalized_lf":   params.NormalizedLF,
			"case_collisions": params.CaseCollisions,
		})
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE agent_delegations
			SET output_payload = jsonb_set(COALESCE(output_payload, '{}'::jsonb), '{_a2a_return}', $3::jsonb, true),
			    updated_at = now()
			WHERE id = $1 AND workspace_id = $2`,
			params.DelegationID, params.WorkspaceID, meta); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// settleDelegationReservation zeroes the locked row's reservation and releases
// exactly that amount back to the parent session. An absent or already-zeroed
// hold is a no-op so callers can retry without double-releasing.
func settleDelegationReservation(ctx context.Context, tx pgx.Tx, row db.AgentDelegation) (protocol.USDAmount, error) {
	if !row.ReservedBudgetUsd.Valid {
		return 0, nil
	}
	amount, err := protocol.FromPGNumeric(row.ReservedBudgetUsd)
	if err != nil {
		return 0, err
	}
	if amount <= 0 {
		return 0, nil
	}
	if !row.ParentSessionID.Valid {
		return 0, errors.New("orchestrator: delegation has no parent session to settle")
	}
	tag, err := tx.Exec(ctx, `
		UPDATE agent_delegations
		SET reserved_budget_usd = 0, updated_at = now()
		WHERE id = $1 AND workspace_id = $2 AND reserved_budget_usd > 0`,
		row.ID, row.WorkspaceID)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, nil
	}
	var released bool
	if err := tx.QueryRow(ctx, `
		SELECT released FROM session_budget_release($1::uuid, $2::numeric, $3::numeric)`,
		row.ParentSessionID, amount.ToPGNumeric(), protocol.USDAmount(0).ToPGNumeric(),
	).Scan(&released); err != nil {
		return 0, err
	}
	if !released {
		return 0, errors.New("orchestrator: parent session not found while settling delegation budget")
	}
	return amount, nil
}

func returnArtifactResponse(out *returnArtifactOutcome) *a2av1.RegisterReturnArtifactResponse {
	resp := &a2av1.RegisterReturnArtifactResponse{
		DelegationId:      pgToUUID(out.row.ID).String(),
		Status:            delegationStatusToProto(out.row.Status),
		MergeStatus:       mergeStatusToProto(out.row.MergeStatus),
		ReturnCommitSha:   derefString(out.row.ReturnCommitSha),
		ReleasedBudgetUsd: out.released.String(),
		BudgetSettled:     out.settled,
	}
	if out.row.ReturnPatchAttachmentID.Valid {
		resp.ReturnPatchAttachmentId = pgToUUID(out.row.ReturnPatchAttachmentID).String()
	}
	return resp
}

func mergeStatusFromProto(status a2av1.MergeStatus) (string, error) {
	switch status {
	case a2av1.MergeStatus_MERGE_STATUS_UNSPECIFIED:
		return "pending", nil
	case a2av1.MergeStatus_MERGE_STATUS_PENDING:
		return "pending", nil
	case a2av1.MergeStatus_MERGE_STATUS_APPLIED, a2av1.MergeStatus_MERGE_STATUS_MERGED:
		return "applied", nil
	case a2av1.MergeStatus_MERGE_STATUS_CONFLICT:
		return "conflict", nil
	default:
		return "", fmt.Errorf("invalid merge_status %v", status)
	}
}

func mergeStatusToProto(status string) a2av1.MergeStatus {
	switch status {
	case "pending":
		return a2av1.MergeStatus_MERGE_STATUS_PENDING
	case "applied":
		return a2av1.MergeStatus_MERGE_STATUS_APPLIED
	case "conflict":
		return a2av1.MergeStatus_MERGE_STATUS_CONFLICT
	case "rejected":
		return a2av1.MergeStatus_MERGE_STATUS_REJECTED
	default:
		return a2av1.MergeStatus_MERGE_STATUS_NONE
	}
}

func normalizeCaseCollisions(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		clean := strings.TrimSpace(p)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func (s *DelegationService) resolveScope(ctx context.Context, rawWorkspaceID string) (db.Scope, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated scope"))
	}
	if raw := strings.TrimSpace(rawWorkspaceID); raw != "" {
		ws, err := uuid.Parse(raw)
		if err != nil || ws == uuid.Nil {
			return db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		if scope.WorkspaceID != nil && *scope.WorkspaceID != ws {
			return db.Scope{}, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		scope.WorkspaceID = &ws
	}
	if scope.WorkspaceID == nil {
		return db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
	}
	return scope, nil
}

func (s *DelegationService) verifyTicket(token, workspaceID string, delegationID uuid.UUID) (*DelegationTicketClaims, error) {
	if s.issuer == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrDelegationTicketDisabled)
	}
	claims, err := s.issuer.Verify(token)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, err)
	}
	if claims.DelegationID != delegationID.String() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	if ws := strings.TrimSpace(workspaceID); ws != "" && claims.WorkspaceID != ws {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	return claims, nil
}

func jwtRegisteredClaims(delegationID, jti uuid.UUID) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{
		Subject: delegationID.String(),
		ID:      jti.String(),
	}
}

func requireUUID(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid %s", field))
	}
	return id, nil
}

func parseCallChain(raw []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := uuid.Parse(strings.TrimSpace(s))
		if err != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid call_chain element"))
		}
		out = append(out, id)
	}
	return out, nil
}

func optionalString(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

func isTerminalSessionStatus(status string) bool {
	switch status {
	case "completed", "failed", "aborted", "archived":
		return true
	}
	return false
}

func isTerminalDelegationStatus(status string) bool {
	switch status {
	case "completed", "failed", "timed_out", "cancelled":
		return true
	}
	return false
}

func collaborationModeString(mode a2av1.CollaborationMode) string {
	switch mode {
	case a2av1.CollaborationMode_COLLABORATION_MODE_DELEGATE:
		return "delegate"
	case a2av1.CollaborationMode_COLLABORATION_MODE_HANDOFF:
		return "handoff"
	case a2av1.CollaborationMode_COLLABORATION_MODE_CONSULT:
		return "consult"
	case a2av1.CollaborationMode_COLLABORATION_MODE_BROADCAST:
		return "broadcast"
	default:
		return ""
	}
}

func collaborationModeToProto(mode string) a2av1.CollaborationMode {
	switch mode {
	case "delegate":
		return a2av1.CollaborationMode_COLLABORATION_MODE_DELEGATE
	case "handoff":
		return a2av1.CollaborationMode_COLLABORATION_MODE_HANDOFF
	case "consult":
		return a2av1.CollaborationMode_COLLABORATION_MODE_CONSULT
	case "broadcast":
		return a2av1.CollaborationMode_COLLABORATION_MODE_BROADCAST
	default:
		return a2av1.CollaborationMode_COLLABORATION_MODE_UNSPECIFIED
	}
}

func delegationStatusToProto(status string) a2av1.DelegationStatus {
	switch status {
	case "pending":
		return a2av1.DelegationStatus_DELEGATION_STATUS_PENDING
	case "dispatched":
		return a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED
	case "running":
		return a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING
	case "waiting_approval":
		return a2av1.DelegationStatus_DELEGATION_STATUS_WAITING_APPROVAL
	case "completed":
		return a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED
	case "failed":
		return a2av1.DelegationStatus_DELEGATION_STATUS_FAILED
	case "timed_out":
		return a2av1.DelegationStatus_DELEGATION_STATUS_TIMED_OUT
	case "cancelled":
		return a2av1.DelegationStatus_DELEGATION_STATUS_CANCELLED
	default:
		return a2av1.DelegationStatus_DELEGATION_STATUS_UNSPECIFIED
	}
}

func normalizeDelegationStatus(status string) (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(status)); s {
	case "pending", "dispatched", "running", "waiting_approval", "completed", "failed", "timed_out", "cancelled":
		return s, nil
	case "":
		return "completed", nil
	default:
		return "", fmt.Errorf("orchestrator: invalid delegation status %q", status)
	}
}

func normalizeMergeStatus(status string) (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(status)); s {
	case "none", "pending", "applied", "conflict", "rejected":
		return s, nil
	case "":
		return "none", nil
	default:
		return "", fmt.Errorf("orchestrator: invalid merge_status %q", status)
	}
}

func validateCommitSHA(sha string) error {
	if len(sha) < 7 || len(sha) > 64 {
		return fmt.Errorf("orchestrator: invalid commit sha length %d", len(sha))
	}
	for _, r := range sha {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		default:
			return errors.New("orchestrator: commit sha must be hexadecimal")
		}
	}
	return nil
}

type cancelDelegationRow struct {
	ID                uuid.UUID
	ParentSessionID   uuid.UUID
	ReservedBudgetUsd pgtype.Numeric
	Status            string
	TicketJti         pgtype.UUID
	TargetDeviceID    pgtype.UUID
}

// lockDelegationsForCancel locks the cancellation targets with FOR UPDATE and
// returns their freshly locked budget/status state.
func lockDelegationsForCancel(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]cancelDelegationRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, parent_session_id, reserved_budget_usd, status, ticket_jti, target_device_id
		FROM agent_delegations
		WHERE id = ANY($1::uuid[])
		ORDER BY id
		FOR UPDATE`, uuidSliceToPG(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]cancelDelegationRow, 0, len(ids))
	for rows.Next() {
		var row cancelDelegationRow
		if err := rows.Scan(&row.ID, &row.ParentSessionID, &row.ReservedBudgetUsd, &row.Status, &row.TicketJti, &row.TargetDeviceID); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// verifyDelegationTicketBinding ensures the presented ticket is the exact one
// recorded for this delegation row and targets the row's device.
func verifyDelegationTicketBinding(claims *DelegationTicketClaims, jti, targetDeviceID pgtype.UUID) error {
	if claims == nil {
		return connect.NewError(connect.CodePermissionDenied, ErrDelegationTicketInvalid)
	}
	if !jti.Valid || claims.ID != pgToUUID(jti).String() {
		return connect.NewError(connect.CodePermissionDenied, errors.New("delegation ticket jti mismatch"))
	}
	if !targetDeviceID.Valid || claims.TargetDeviceID != pgToUUID(targetDeviceID).String() {
		return connect.NewError(connect.CodePermissionDenied, errors.New("delegation ticket target device mismatch"))
	}
	return nil
}

func mapDelegationError(err error) error {
	if err == nil {
		return nil
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
	}
	if errors.Is(err, ErrDelegationNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	if errors.Is(err, ErrDelegationNoExecuteAccess) {
		return connect.NewError(connect.CodePermissionDenied, err)
	}
	if errors.Is(err, ErrDelegationConcurrencyLimit) || errors.Is(err, ErrDelegationBudgetReserve) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}
