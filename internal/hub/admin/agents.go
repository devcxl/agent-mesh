package admin

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ListAgents returns workspace agents plus, by default, global agents. It is a
// read-only projection: prompts and builtin tool keys are exposed, but nothing
// is mutated and agent_tools RLS still scopes the tool join.
func (s *Service) ListAgents(
	ctx context.Context,
	req *connect.Request[adminv1.ListAgentsRequest],
) (*connect.Response[adminv1.ListAgentsResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}
	includeGlobal := true
	if req.Msg.IncludeGlobal != nil {
		includeGlobal = req.Msg.GetIncludeGlobal()
	}

	params := db.AdminListAgentsParams{
		WorkspaceID:   pgUUID(wsID),
		IncludeGlobal: includeGlobal,
		PageOffset:    offset,
		PageLimit:     limit,
	}

	scope := db.Scope{UserID: p.UserID, WorkspaceID: &wsID}
	var resp adminv1.ListAgentsResponse

	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveUserTx(ctx, tx, *p.UserID); err != nil {
			return err
		}
		if _, err := requireWorkspaceRoleTx(ctx, tx, wsID, *p.UserID, "owner", "admin", "member", "viewer"); err != nil {
			return err
		}

		q := db.New(tx)
		rows, err := q.AdminListAgents(ctx, params)
		if err != nil {
			return err
		}

		pgAgentIDs := make([]pgtype.UUID, 0, len(rows))
		for _, row := range rows {
			pgAgentIDs = append(pgAgentIDs, row.ID)
		}
		toolKeys := make(map[uuid.UUID][]string, len(rows))
		if len(pgAgentIDs) > 0 {
			keyRows, err := q.AdminListAgentToolKeys(ctx, pgAgentIDs)
			if err != nil {
				return err
			}
			for _, keyRow := range keyRows {
				if keyRow.BuiltinKey == nil {
					continue
				}
				id := uuid.UUID(keyRow.AgentID.Bytes)
				toolKeys[id] = append(toolKeys[id], *keyRow.BuiltinKey)
			}
		}

		for _, row := range rows {
			id := uuid.UUID(row.ID.Bytes)
			budget := ""
			if row.DefaultBudgetUsd.Valid {
				amt, err := protocol.FromPGNumeric(row.DefaultBudgetUsd)
				if err != nil {
					return fmt.Errorf("convert agent %s default_budget_usd: %w", id, err)
				}
				budget = amt.String()
			}
			resp.Agents = append(resp.Agents, &adminv1.AgentSummary{
				Id:               id.String(),
				WorkspaceId:      pgUUIDPtrString(row.WorkspaceID),
				Name:             row.Name,
				RoleType:         row.RoleType,
				ModelId:          pgUUIDString(row.ModelID),
				ModelDisplayName: row.ModelDisplayName,
				SystemPrompt:     row.SystemPrompt,
				IsDefault:        row.IsDefault,
				MaxSteps:         row.MaxSteps,
				DefaultBudgetUsd: budget,
				ToolKeys:         toolKeys[id],
				CreatedAt:        timestamppb.New(row.CreatedAt.Time),
				UpdatedAt:        timestamppb.New(row.UpdatedAt.Time),
			})
		}

		total, err := q.AdminCountAgents(ctx, db.AdminCountAgentsParams{
			WorkspaceID:   params.WorkspaceID,
			IncludeGlobal: params.IncludeGlobal,
		})
		if err != nil {
			return err
		}
		resp.TotalCount = total
		return nil
	})
	if txErr != nil {
		var connectErr *connect.Error
		if errors.As(txErr, &connectErr) {
			return nil, connectErr
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list agents failed: %w", txErr))
	}
	return connect.NewResponse(&resp), nil
}
