package delegation

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultListDelegationsLimit int32 = 50
	maxListDelegationsLimit     int32 = 200
)

// ListDelegations is the admin-console read path for A2A delegations. It is
// workspace-scoped and read-only: the auth interceptor
// validates membership/device grants, resolveScope rejects a body/header
// workspace mismatch, and the query runs in a scoped READ ONLY transaction so
// RLS enforces the same boundary. Ticket columns are neither selected nor
// projected.
func (s *DelegationService) ListDelegations(
	ctx context.Context,
	req *connect.Request[a2av1.ListDelegationsRequest],
) (*connect.Response[a2av1.ListDelegationsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg
	if strings.TrimSpace(msg.GetWorkspaceId()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
	}
	scope, err := s.resolveScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	limit, offset, err := normalizeDelegationPagination(msg.GetLimit(), msg.GetOffset())
	if err != nil {
		return nil, err
	}
	statuses, err := delegationStatusesFromProto(msg.GetStatus())
	if err != nil {
		return nil, err
	}
	parentSessionID, err := parseOptionalUUIDPtr(msg.GetParentSessionId(), "parent_session_id")
	if err != nil {
		return nil, err
	}
	targetAgentID, err := parseOptionalUUIDPtr(msg.GetTargetAgentId(), "target_agent_id")
	if err != nil {
		return nil, err
	}
	targetDeviceID, err := parseOptionalUUIDPtr(msg.GetTargetDeviceId(), "target_device_id")
	if err != nil {
		return nil, err
	}
	createdFrom, err := delegationTimeBound(msg.GetFrom(), "from")
	if err != nil {
		return nil, err
	}
	createdTo, err := delegationTimeBound(msg.GetTo(), "to")
	if err != nil {
		return nil, err
	}
	if createdFrom.Valid && createdTo.Valid && createdFrom.Time.After(createdTo.Time) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from must not be after to"))
	}

	params := db.DelegationListForWorkspaceParams{
		WorkspaceID:     uuidToPG(*scope.WorkspaceID),
		Statuses:        statuses,
		ParentSessionID: uuidPtrToPG(parentSessionID),
		TargetAgentID:   uuidPtrToPG(targetAgentID),
		TargetDeviceID:  uuidPtrToPG(targetDeviceID),
		CreatedFrom:     createdFrom,
		CreatedTo:       createdTo,
		PageLimit:       limit,
		PageOffset:      offset,
	}
	countParams := db.DelegationCountForWorkspaceParams{
		WorkspaceID:     params.WorkspaceID,
		Statuses:        params.Statuses,
		ParentSessionID: params.ParentSessionID,
		TargetAgentID:   params.TargetAgentID,
		TargetDeviceID:  params.TargetDeviceID,
		CreatedFrom:     params.CreatedFrom,
		CreatedTo:       params.CreatedTo,
	}

	var resp *a2av1.ListDelegationsResponse
	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		rows, err := q.DelegationListForWorkspace(ctx, params)
		if err != nil {
			return err
		}
		total, err := q.DelegationCountForWorkspace(ctx, countParams)
		if err != nil {
			return err
		}

		summaries := make([]*a2av1.DelegationSummary, 0, len(rows))
		for _, row := range rows {
			summary, err := delegationSummaryFromListRow(row)
			if err != nil {
				return err
			}
			summaries = append(summaries, summary)
		}
		resp = &a2av1.ListDelegationsResponse{Delegations: summaries, TotalCount: total}
		return nil
	})
	if txErr != nil {
		return nil, mapDelegationReadError(txErr, "list delegations")
	}
	return connect.NewResponse(resp), nil
}

// GetDelegation returns one delegation with return-artifact metadata and the
// created/dispatched/completed timeline. Unknown and cross-workspace ids are
// reported as NotFound; ticket columns never reach the response.
func (s *DelegationService) GetDelegation(
	ctx context.Context,
	req *connect.Request[a2av1.GetDelegationRequest],
) (*connect.Response[a2av1.GetDelegationResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg
	if strings.TrimSpace(msg.GetWorkspaceId()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
	}
	scope, err := s.resolveScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	delegationID, err := requireUUID(msg.GetDelegationId(), "delegation_id")
	if err != nil {
		return nil, err
	}

	var detail *a2av1.DelegationDetail
	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.DelegationGet(ctx, uuidToPG(delegationID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
			}
			return err
		}
		// Defense in depth: RLS should already hide foreign rows, but a
		// mismatched workspace must never be readable even if the policy is
		// relaxed later.
		if pgToUUID(row.WorkspaceID) != *scope.WorkspaceID {
			return connect.NewError(connect.CodeNotFound, ErrDelegationNotFound)
		}

		summary, err := delegationSummaryFromModel(row)
		if err != nil {
			return err
		}
		detail = &a2av1.DelegationDetail{
			Delegation: summary,
			Timeline:   delegationTimeline(row),
		}

		if row.ReturnPatchAttachmentID.Valid {
			artifact, err := q.DelegationGetReturnArtifact(ctx, db.DelegationGetReturnArtifactParams{
				AttachmentID: row.ReturnPatchAttachmentID,
				WorkspaceID:  row.WorkspaceID,
			})
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				// The attachment was deleted after registration; the
				// delegation row keeps the id but has no metadata to show.
			} else {
				detail.ReturnArtifact = &a2av1.DelegationAttachmentRef{
					AttachmentId: pgToUUID(artifact.ID).String(),
					Kind:         gitArtifactKindToProto(artifact.Kind),
					Filename:     artifact.Filename,
					MimeType:     artifact.MimeType,
					SizeBytes:    artifact.SizeBytes,
					Sha256:       artifact.Sha256,
				}
			}
		}
		return nil
	})
	if txErr != nil {
		return nil, mapDelegationReadError(txErr, "get delegation")
	}
	return connect.NewResponse(&a2av1.GetDelegationResponse{Detail: detail}), nil
}

func normalizeDelegationPagination(limit, offset int32) (int32, int32, error) {
	if limit < 0 {
		return 0, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if offset < 0 {
		return 0, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("offset must be non-negative"))
	}
	if limit == 0 {
		limit = defaultListDelegationsLimit
	}
	if limit > maxListDelegationsLimit {
		limit = maxListDelegationsLimit
	}
	return limit, offset, nil
}

func delegationStatusesFromProto(statuses []a2av1.DelegationStatus) ([]string, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(statuses))
	out := make([]string, 0, len(statuses))
	for _, status := range statuses {
		normalized, err := delegationStatusFromProto(status)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

func delegationStatusFromProto(status a2av1.DelegationStatus) (string, error) {
	switch status {
	case a2av1.DelegationStatus_DELEGATION_STATUS_PENDING:
		return "pending", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED:
		return "dispatched", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING:
		return "running", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_WAITING_APPROVAL:
		return "waiting_approval", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED:
		return "completed", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_FAILED:
		return "failed", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_TIMED_OUT:
		return "timed_out", nil
	case a2av1.DelegationStatus_DELEGATION_STATUS_CANCELLED:
		return "cancelled", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("unsupported delegation status filter %s", status))
	}
}

func parseOptionalUUIDPtr(raw, field string) (*uuid.UUID, error) {
	id, err := connectx.ParseOptionalUUID(raw, field)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return id, nil
}

func delegationTimeBound(ts *timestamppb.Timestamp, field string) (pgtype.Timestamptz, error) {
	if ts == nil {
		return pgtype.Timestamptz{}, nil
	}
	if err := ts.CheckValid(); err != nil {
		return pgtype.Timestamptz{}, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("invalid %s timestamp: %w", field, err))
	}
	return pgtype.Timestamptz{Time: ts.AsTime().UTC(), Valid: true}, nil
}

func delegationSummaryFromListRow(row db.DelegationListForWorkspaceRow) (*a2av1.DelegationSummary, error) {
	budget, err := delegationUSDString(row.BudgetLimitUsd)
	if err != nil {
		return nil, err
	}
	spent, err := delegationUSDString(row.SpentUsd)
	if err != nil {
		return nil, err
	}
	reserved, err := delegationUSDString(row.ReservedBudgetUsd)
	if err != nil {
		return nil, err
	}
	return &a2av1.DelegationSummary{
		Id:                   pgToUUID(row.ID).String(),
		WorkspaceId:          pgToUUID(row.WorkspaceID).String(),
		ParentSessionId:      pgToUUID(row.ParentSessionID).String(),
		ChildSessionId:       pgToUUID(row.ChildSessionID).String(),
		SourceAgentId:        pgToUUID(row.SourceAgentID).String(),
		SourceDeviceId:       pgToUUID(row.SourceDeviceID).String(),
		TargetAgentId:        pgToUUID(row.TargetAgentID).String(),
		TargetDeviceId:       pgToUUID(row.TargetDeviceID).String(),
		CollaborationMode:    collaborationModeToProto(row.CollaborationMode),
		DelegationDepth:      int32(row.DelegationDepth),
		CallChain:            uuidStrings(pgSliceToUUID(row.CallChain)),
		Status:               delegationStatusToProto(row.Status),
		BudgetLimitUsd:       budget,
		SpentUsd:             spent,
		ReservedBudgetUsd:    reserved,
		GitSyncRef:           connectx.DerefString(row.GitSyncRef),
		GitPatchAttachmentId: pgToUUID(row.GitPatchAttachmentID).String(),
		ReturnArtifactId:     pgToUUID(row.ReturnPatchAttachmentID).String(),
		DispatchedAt:         delegationTimestamp(row.DispatchedAt),
		CompletedAt:          delegationTimestamp(row.CompletedAt),
		DeadlineAt:           delegationTimestamp(row.DeadlineAt),
		CreatedAt:            delegationTimestamp(row.CreatedAt),
		MergeStatus:          mergeStatusToProto(row.MergeStatus),
	}, nil
}

func delegationSummaryFromModel(row db.AgentDelegation) (*a2av1.DelegationSummary, error) {
	budget, err := delegationUSDString(row.BudgetLimitUsd)
	if err != nil {
		return nil, err
	}
	spent, err := delegationUSDString(row.SpentUsd)
	if err != nil {
		return nil, err
	}
	reserved, err := delegationUSDString(row.ReservedBudgetUsd)
	if err != nil {
		return nil, err
	}
	return &a2av1.DelegationSummary{
		Id:                   pgToUUID(row.ID).String(),
		WorkspaceId:          pgToUUID(row.WorkspaceID).String(),
		ParentSessionId:      pgToUUID(row.ParentSessionID).String(),
		ChildSessionId:       pgToUUID(row.ChildSessionID).String(),
		SourceAgentId:        pgToUUID(row.SourceAgentID).String(),
		SourceDeviceId:       pgToUUID(row.SourceDeviceID).String(),
		TargetAgentId:        pgToUUID(row.TargetAgentID).String(),
		TargetDeviceId:       pgToUUID(row.TargetDeviceID).String(),
		CollaborationMode:    collaborationModeToProto(row.CollaborationMode),
		DelegationDepth:      int32(row.DelegationDepth),
		CallChain:            uuidStrings(pgSliceToUUID(row.CallChain)),
		Status:               delegationStatusToProto(row.Status),
		BudgetLimitUsd:       budget,
		SpentUsd:             spent,
		ReservedBudgetUsd:    reserved,
		GitSyncRef:           connectx.DerefString(row.GitSyncRef),
		GitPatchAttachmentId: pgToUUID(row.GitPatchAttachmentID).String(),
		ReturnArtifactId:     pgToUUID(row.ReturnPatchAttachmentID).String(),
		DispatchedAt:         delegationTimestamp(row.DispatchedAt),
		CompletedAt:          delegationTimestamp(row.CompletedAt),
		DeadlineAt:           delegationTimestamp(row.DeadlineAt),
		CreatedAt:            delegationTimestamp(row.CreatedAt),
		MergeStatus:          mergeStatusToProto(row.MergeStatus),
	}, nil
}

func delegationTimeline(row db.AgentDelegation) []*a2av1.DelegationTimelineEntry {
	entries := make([]*a2av1.DelegationTimelineEntry, 0, 3)
	if at := delegationTimestamp(row.CreatedAt); at != nil {
		entries = append(entries, &a2av1.DelegationTimelineEntry{Event: "created", At: at})
	}
	if at := delegationTimestamp(row.DispatchedAt); at != nil {
		entries = append(entries, &a2av1.DelegationTimelineEntry{Event: "dispatched", At: at})
	}
	if at := delegationTimestamp(row.CompletedAt); at != nil {
		entries = append(entries, &a2av1.DelegationTimelineEntry{Event: "completed", At: at})
	}
	return entries
}

func delegationUSDString(n pgtype.Numeric) (string, error) {
	if !n.Valid {
		return protocol.USDAmount(0).String(), nil
	}
	amount, err := protocol.FromPGNumeric(n)
	if err != nil {
		return "", fmt.Errorf("convert delegation budget: %w", err)
	}
	return amount.String(), nil
}

func delegationTimestamp(ts pgtype.Timestamptz) *timestamppb.Timestamp {
	if !ts.Valid {
		return nil
	}
	return timestamppb.New(ts.Time)
}

func gitArtifactKindToProto(kind string) a2av1.GitArtifactKind {
	switch kind {
	case "git_patch":
		return a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_PATCH
	case "git_bundle":
		return a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_BUNDLE
	default:
		return a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_UNSPECIFIED
	}
}

// mapDelegationReadError preserves ConnectRPC status codes (NotFound,
// PermissionDenied, InvalidArgument) raised inside the read transaction and
// wraps everything else as an internal error with the operation name.
func mapDelegationReadError(err error, operation string) error {
	if err == nil {
		return nil
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s failed: %w", operation, err))
}
