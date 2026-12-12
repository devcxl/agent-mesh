package gateway

import (
	"context"
	"errors"
	"math"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	defaultListSessionsLimit = 50
	maxListSessionsLimit     = 200
)

// ListSessions returns one page of session summaries for the caller's
// workspace. It is the read path behind the Web/Desktop session browser and
// history view: workspace membership/device grants are checked by the auth
// interceptor and requireWriteWorkspaceScope, while session rows are filtered
// by PostgreSQL RLS and the explicit workspace_id predicate.
//
// Ordering is deterministic (created_at DESC, id DESC), so limit/offset pages
// are stable for a stable window.
func (s *Server) ListSessions(
	ctx context.Context,
	req *connect.Request[hubv1.ListSessionsRequest],
) (*connect.Response[hubv1.ListSessionsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	if strings.TrimSpace(req.Msg.GetWorkspaceId()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
	}
	// workspace_id must agree with an authenticated X-Workspace-Id scope; the
	// helper also resolves membership/device grants through the RLS context.
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	limit := int(req.Msg.GetLimit())
	if limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if limit == 0 {
		limit = defaultListSessionsLimit
	}
	if limit > maxListSessionsLimit {
		limit = maxListSessionsLimit
	}

	offset := int(req.Msg.GetOffset())
	if offset < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("offset must be non-negative"))
	}

	var taskID *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetTaskId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
		}
		taskID = &parsed
	}

	status, err := protoSessionStatusToDB(req.Msg.GetStatus())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var resp *hubv1.ListSessionsResponse
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		rows, err := q.ListSessionsForWorkspace(ctx, db.ListSessionsForWorkspaceParams{
			WorkspaceID: sessionUUIDToPG(*scope.WorkspaceID),
			Status:      status,
			TaskID:      sessionUUIDToPGPtr(taskID),
			PageLimit:   int32(limit),
			PageOffset:  int32(offset),
		})
		if err != nil {
			return err
		}
		total, err := q.CountSessionsForWorkspace(ctx, db.CountSessionsForWorkspaceParams{
			WorkspaceID: sessionUUIDToPG(*scope.WorkspaceID),
			Status:      status,
			TaskID:      sessionUUIDToPGPtr(taskID),
		})
		if err != nil {
			return err
		}

		summaries := make([]*hubv1.SessionSummary, 0, len(rows))
		for _, row := range rows {
			summary, err := sessionSummaryFromRow(row)
			if err != nil {
				return err
			}
			summaries = append(summaries, summary)
		}
		resp = &hubv1.ListSessionsResponse{Sessions: summaries, TotalCount: total}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "list sessions")
	}
	return connect.NewResponse(resp), nil
}

func sessionSummaryFromRow(row db.ListSessionsForWorkspaceRow) (*hubv1.SessionSummary, error) {
	maxBudget, err := numericToUSDString(row.MaxBudgetUsd)
	if err != nil {
		return nil, err
	}
	spent, err := numericToUSDString(row.SpentUsd)
	if err != nil {
		return nil, err
	}
	reserved, err := numericToUSDString(row.ReservedBudgetUsd)
	if err != nil {
		return nil, err
	}

	summary := &hubv1.SessionSummary{
		Id:                row.ID.String(),
		WorkspaceId:       row.WorkspaceID.String(),
		TaskId:            sessionUUIDStr(row.TaskID),
		ParentSessionId:   sessionUUIDStr(row.ParentSessionID),
		DeviceId:          sessionUUIDStr(row.DeviceID),
		WorktreeId:        sessionUUIDStr(row.WorktreeID),
		AgentId:           row.AgentID.String(),
		Title:             row.Title,
		Status:            dbSessionStatusToProto(row.Status),
		SpentUsd:          spent,
		MaxBudgetUsd:      maxBudget,
		ReservedBudgetUsd: reserved,
		MessageCount:      int32(min(row.MessageCount, math.MaxInt32)),
		CallChain:         sessionUUIDSliceStr(row.CallChain),
	}
	if row.CreatedAt.Valid {
		summary.CreatedAt = timestamppb.New(row.CreatedAt.Time)
	}
	if row.UpdatedAt.Valid {
		summary.UpdatedAt = timestamppb.New(row.UpdatedAt.Time)
	}
	return summary, nil
}

// protoSessionStatusToDB maps the request enum to the sessions.status value.
// UNSPECIFIED means "no filter"; any other unknown value is rejected rather
// than silently returning an unfiltered page.
func protoSessionStatusToDB(s hubv1.SessionStatus) (*string, error) {
	var status string
	switch s {
	case hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED:
		return nil, nil
	case hubv1.SessionStatus_SESSION_STATUS_QUEUED:
		status = "queued"
	case hubv1.SessionStatus_SESSION_STATUS_ACTIVE:
		status = "active"
	case hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL:
		status = "waiting_approval"
	case hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT:
		status = "waiting_input"
	case hubv1.SessionStatus_SESSION_STATUS_PAUSED:
		status = "paused"
	case hubv1.SessionStatus_SESSION_STATUS_COMPLETED:
		status = "completed"
	case hubv1.SessionStatus_SESSION_STATUS_FAILED:
		status = "failed"
	case hubv1.SessionStatus_SESSION_STATUS_ABORTED:
		status = "aborted"
	case hubv1.SessionStatus_SESSION_STATUS_ARCHIVED:
		status = "archived"
	default:
		return nil, errors.New("invalid status")
	}
	return &status, nil
}

func sessionUUIDToPG(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func sessionUUIDToPGPtr(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return sessionUUIDToPG(*id)
}

func sessionUUIDStr(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}

func sessionUUIDSliceStr(ids []pgtype.UUID) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id.Valid {
			out = append(out, uuid.UUID(id.Bytes).String())
		}
	}
	return out
}
