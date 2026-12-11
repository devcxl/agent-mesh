package main

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// authenticateHTTPDeviceToken validates a Hub-signed Device JWT for the HTTP SSE
// plane. Unlike the ConnectRPC device path it does not require a WireGuard peer
// IP (SSE is TLS-authenticated on the public plane); the device secret and the
// `device_workspaces` grant are the binding.
//
// When a workspace is requested, access is fail-closed: a device without an
// explicit `device_workspaces` row is rejected, matching the WSS tunnel rules.
func authenticateHTTPDeviceToken(
	ctx context.Context,
	pool *pgxpool.Pool,
	jwtMgr *auth.JWTManager,
	token string,
	wsID *uuid.UUID,
) (db.Scope, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("empty device token"))
	}
	claims, err := jwtMgr.VerifyDeviceToken(token)
	if err != nil {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired device token"))
	}

	var authErr error
	txErr := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var tokenVer int32
		if err := tx.QueryRow(ctx,
			`SELECT status, auth_token_version FROM devices WHERE id = $1`,
			claims.DeviceID,
		).Scan(&status, &tokenVer); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
				return nil
			}
			return err
		}
		if status == "revoked" {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token revoked"))
			return nil
		}
		if tokenVer != claims.DeviceTokenVersion {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token version revoked"))
			return nil
		}
		if wsID != nil {
			var accessMode string
			if err := tx.QueryRow(ctx,
				`SELECT access_mode FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`,
				claims.DeviceID, *wsID,
			).Scan(&accessMode); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					authErr = connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to workspace"))
					return nil
				}
				return err
			}
		}
		return nil
	})
	if txErr != nil {
		return db.Scope{}, connect.NewError(connect.CodeInternal, txErr)
	}
	if authErr != nil {
		return db.Scope{}, authErr
	}

	did := claims.DeviceID
	return db.Scope{DeviceID: &did, WorkspaceID: wsID}, nil
}
