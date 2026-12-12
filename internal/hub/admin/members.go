package admin

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// ListWorkspaceMembers returns the workspace roster. workspace_members RLS is
// self-only, so this runs in a system transaction after an explicit owner/admin
// membership check; only that workspace's members are ever selected.
func (s *Service) ListWorkspaceMembers(
	ctx context.Context,
	req *connect.Request[adminv1.ListWorkspaceMembersRequest],
) (*connect.Response[adminv1.ListWorkspaceMembersResponse], error) {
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

	var resp adminv1.ListWorkspaceMembersResponse
	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveUserTx(ctx, tx, *p.UserID); err != nil {
			return err
		}
		if _, err := requireWorkspaceRoleTx(ctx, tx, wsID, *p.UserID, "owner", "admin"); err != nil {
			return err
		}

		q := db.New(tx)
		rows, err := q.AdminListWorkspaceMembers(ctx, db.AdminListWorkspaceMembersParams{
			WorkspaceID: pgUUID(wsID),
			Query:       queryPtr(req.Msg.GetQuery()),
			PageOffset:  offset,
			PageLimit:   limit,
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			resp.Members = append(resp.Members, &adminv1.WorkspaceMemberSummary{
				UserId:      pgUUIDString(row.UserID),
				Email:       row.Email,
				DisplayName: row.DisplayName,
				Role:        workspaceRoleToProto(row.Role),
				CreatedAt:   timestamppb.New(row.CreatedAt.Time),
			})
		}
		total, err := q.AdminCountWorkspaceMembers(ctx, db.AdminCountWorkspaceMembersParams{
			WorkspaceID: pgUUID(wsID),
			Query:       queryPtr(req.Msg.GetQuery()),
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
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list workspace members failed: %w", txErr))
	}
	return connect.NewResponse(&resp), nil
}
