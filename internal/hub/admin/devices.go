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
)

// ListDevices returns devices holding a grant to the requested workspace.
//
// devices/device_endpoints carry no RLS, so tenant isolation comes from the
// device_workspaces grant join plus the explicit membership check below. Grants
// and endpoints are re-filtered by the same workspace; PSK, fingerprint, and
// token material are never selected.
func (s *Service) ListDevices(
	ctx context.Context,
	req *connect.Request[adminv1.ListDevicesRequest],
) (*connect.Response[adminv1.ListDevicesResponse], error) {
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
	status, err := deviceStatusFromProto(req.Msg.GetStatus())
	if err != nil {
		return nil, err
	}
	params := db.AdminListDevicesByWorkspaceParams{
		WorkspaceID:    pgUUID(wsID),
		IncludeRevoked: req.Msg.GetIncludeRevoked(),
		PageOffset:     offset,
		PageLimit:      limit,
	}
	if status != "" {
		params.Status = &status
	}

	scope := db.Scope{UserID: p.UserID, WorkspaceID: &wsID}
	var resp adminv1.ListDevicesResponse

	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveUserTx(ctx, tx, *p.UserID); err != nil {
			return err
		}
		// Any workspace role (including viewer) may read granted devices.
		if _, err := requireWorkspaceRoleTx(ctx, tx, wsID, *p.UserID, "owner", "admin", "member", "viewer"); err != nil {
			return err
		}

		q := db.New(tx)
		rows, err := q.AdminListDevicesByWorkspace(ctx, params)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			total, err := q.AdminCountDevicesByWorkspace(ctx, db.AdminCountDevicesByWorkspaceParams{
				WorkspaceID:    params.WorkspaceID,
				IncludeRevoked: params.IncludeRevoked,
				Status:         params.Status,
			})
			if err != nil {
				return err
			}
			resp.TotalCount = total
			return nil
		}

		pgDeviceIDs := make([]pgtype.UUID, 0, len(rows))
		for _, row := range rows {
			pgDeviceIDs = append(pgDeviceIDs, row.ID)
		}

		grantsByDevice, err := q.AdminListDeviceGrants(ctx, db.AdminListDeviceGrantsParams{
			DeviceIds:   pgDeviceIDs,
			WorkspaceID: pgUUID(wsID),
		})
		if err != nil {
			return err
		}
		grants := make(map[uuid.UUID][]*adminv1.DeviceWorkspaceGrant, len(grantsByDevice))
		for _, grant := range grantsByDevice {
			id := uuid.UUID(grant.DeviceID.Bytes)
			grants[id] = append(grants[id], &adminv1.DeviceWorkspaceGrant{
				WorkspaceId: pgUUIDString(grant.WorkspaceID),
				AccessMode:  deviceAccessModeToProto(grant.AccessMode),
			})
		}

		endpointsByDevice, err := q.AdminListDeviceEndpoints(ctx, db.AdminListDeviceEndpointsParams{
			WorkspaceID: pgUUID(wsID),
			DeviceIds:   pgDeviceIDs,
		})
		if err != nil {
			return err
		}
		endpoints := make(map[uuid.UUID][]*adminv1.DeviceEndpointSummary, len(endpointsByDevice))
		for _, ep := range endpointsByDevice {
			id := uuid.UUID(ep.DeviceID.Bytes)
			endpoints[id] = append(endpoints[id], &adminv1.DeviceEndpointSummary{
				ServiceType:       ep.ServiceType,
				Protocol:          ep.Protocol,
				Port:              ep.Port,
				HealthStatus:      ep.HealthStatus,
				LastHealthCheckAt: timestampOrNil(ep.LastHealthCheckAt),
			})
		}

		for _, row := range rows {
			id := uuid.UUID(row.ID.Bytes)
			summary := &adminv1.DeviceSummary{
				Id:                   id.String(),
				Name:                 row.Name,
				DeviceType:           row.DeviceType,
				AclRole:              row.AclRole,
				Status:               row.Status,
				OwnerUserId:          pgUUIDPtrString(row.OwnerUserID),
				LastSeenAt:           timestampOrNil(row.LastSeenAt),
				WgLastHandshakeAt:    timestampOrNil(row.WgLastHandshakeAt),
				ProtocolVersion:      row.ProtocolVersion,
				SupportedBuiltinKeys: row.SupportedBuiltinKeys,
				WorkspaceGrants:      grants[id],
				Endpoints:            endpoints[id],
				CreatedAt:            timestamppb.New(row.CreatedAt.Time),
				UpdatedAt:            timestamppb.New(row.UpdatedAt.Time),
			}
			if row.WgIp != nil {
				summary.WgIp = row.WgIp.String()
			}
			resp.Devices = append(resp.Devices, summary)
		}

		total, err := q.AdminCountDevicesByWorkspace(ctx, db.AdminCountDevicesByWorkspaceParams{
			WorkspaceID:    params.WorkspaceID,
			IncludeRevoked: params.IncludeRevoked,
			Status:         params.Status,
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
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list devices failed: %w", txErr))
	}
	return connect.NewResponse(&resp), nil
}
