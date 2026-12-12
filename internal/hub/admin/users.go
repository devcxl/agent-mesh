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

// ListUsers returns system users. The users table has no RLS, so the explicit
// active system owner/admin check below is the only tenant-wide gate.
func (s *Service) ListUsers(
	ctx context.Context,
	req *connect.Request[adminv1.ListUsersRequest],
) (*connect.Response[adminv1.ListUsersResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}
	systemRole, err := systemRoleFromProto(req.Msg.GetSystemRole())
	if err != nil {
		return nil, err
	}
	status, err := userStatusFromProto(req.Msg.GetStatus())
	if err != nil {
		return nil, err
	}

	params := db.AdminListUsersParams{
		Query:      queryPtr(req.Msg.GetQuery()),
		PageOffset: offset,
		PageLimit:  limit,
	}
	if systemRole != "" {
		params.SystemRole = &systemRole
	}
	if status != "" {
		params.Status = &status
	}

	var resp adminv1.ListUsersResponse
	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveSystemAdminTx(ctx, tx, *p.UserID); err != nil {
			return err
		}
		q := db.New(tx)
		rows, err := q.AdminListUsers(ctx, params)
		if err != nil {
			return err
		}
		for _, row := range rows {
			resp.Users = append(resp.Users, &adminv1.SystemUserSummary{
				Id:           pgUUIDString(row.ID),
				Email:        row.Email,
				DisplayName:  row.DisplayName,
				SystemRole:   systemRoleToProto(row.SystemRole),
				Status:       userStatusToProto(row.Status),
				AuthProvider: authProviderToProto(row.AuthProvider),
				CreatedAt:    timestamppb.New(row.CreatedAt.Time),
			})
		}
		total, err := q.AdminCountUsers(ctx, db.AdminCountUsersParams{
			Query:      params.Query,
			SystemRole: params.SystemRole,
			Status:     params.Status,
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
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list users failed: %w", txErr))
	}
	return connect.NewResponse(&resp), nil
}
