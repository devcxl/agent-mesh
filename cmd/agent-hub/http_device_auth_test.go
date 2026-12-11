package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

type httpAuthFixture struct {
	userID    uuid.UUID
	wsID      uuid.UUID
	otherWS   uuid.UUID
	deviceID  uuid.UUID
	jwt       *auth.JWTManager
	deviceJWT string
}

func seedHTTPAuthFixture(t *testing.T) (httpAuthFixture, *pgxpool.Pool) {
	t.Helper()
	sysPool, appPool := db.OpenTestPools(t)
	f := httpAuthFixture{
		userID:   uuid.New(),
		wsID:     uuid.New(),
		otherWS:  uuid.New(),
		deviceID: uuid.New(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'SSE Owner', 'owner')`, f.userID, "sse-"+f.userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name) VALUES ($1, 'sse-ws'), ($2, 'sse-ws-other')`, f.wsID, f.otherWS); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, status)
			VALUES ($1, $2, 'SSE Device', 'desktop', 'worker_node', 'online')`,
			f.deviceID, "sse-device-"+f.deviceID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode)
			VALUES ($1, $2, 'execute')`, f.deviceID, f.wsID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed http auth fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id IN ($1, $2)`, f.wsID, f.otherWS)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, f.deviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
			return nil
		})
	})

	jwtMgr, err := auth.NewJWTManager([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	f.jwt = jwtMgr
	token, err := jwtMgr.IssueDeviceToken(f.deviceID, 1)
	if err != nil {
		t.Fatalf("IssueDeviceToken: %v", err)
	}
	f.deviceJWT = token
	return f, appPool
}

func TestAuthenticateHTTPDeviceTokenBinding(t *testing.T) {
	f, pool := seedHTTPAuthFixture(t)

	t.Run("header device token with matching workspace", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		scope, err := authenticateHTTPViaJWT(req, f.jwt, pool)
		if err != nil {
			t.Fatalf("authenticateHTTPViaJWT: %v", err)
		}
		if scope.DeviceID == nil || *scope.DeviceID != f.deviceID {
			t.Fatalf("scope device = %v, want %s", scope.DeviceID, f.deviceID)
		}
		if scope.WorkspaceID == nil || *scope.WorkspaceID != f.wsID {
			t.Fatalf("scope workspace = %v, want %s", scope.WorkspaceID, f.wsID)
		}
		if scope.UserID != nil {
			t.Fatalf("device scope must not carry a user id: %+v", scope)
		}
	})

	t.Run("bearer device token is accepted", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.Header.Set(auth.HeaderAuthorization, "Bearer "+f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		scope, err := authenticateHTTPViaJWT(req, f.jwt, pool)
		if err != nil {
			t.Fatalf("authenticateHTTPViaJWT: %v", err)
		}
		if scope.DeviceID == nil || *scope.DeviceID != f.deviceID {
			t.Fatalf("scope device = %v, want %s", scope.DeviceID, f.deviceID)
		}
	})

	t.Run("device without workspace grant is rejected", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.otherWS.String())

		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("mismatched workspace error = %v, want permission_denied", err)
		}
	})

	t.Run("revoked device is rejected", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE devices SET status = 'revoked' WHERE id = $1`, f.deviceID)
			return err
		}); err != nil {
			t.Fatalf("revoke device: %v", err)
		}
		t.Cleanup(func() {
			_ = db.WithSystemTx(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE devices SET status = 'online' WHERE id = $1`, f.deviceID)
				return err
			})
		})

		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("revoked device error = %v, want unauthenticated", err)
		}
	})
}
