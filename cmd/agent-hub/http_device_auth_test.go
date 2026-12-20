package main

import (
	"context"
	"fmt"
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
	wgIP      string
	jwt       *auth.JWTManager
	deviceJWT string
	userJWT   string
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
	// Derive a unique valid /32 mesh address from the device UUID.
	octet3, octet4 := int(f.deviceID[0]), int(f.deviceID[1])
	if octet3 == 0 && (octet4 == 0 || octet4 == 1) {
		octet4 = 2
	}
	if octet3 == 255 && octet4 == 255 {
		octet4 = 254
	}
	f.wgIP = fmt.Sprintf("10.66.%d.%d", octet3, octet4)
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
		if _, err := tx.Exec(ctx, `INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, wg_ip, wg_public_key, status)
			VALUES ($1, $2, 'SSE Device', 'desktop', 'worker_node', $3::inet, $4, 'online')`,
			f.deviceID, "sse-device-"+f.deviceID.String(), f.wgIP+"/32", "sse-wg-"+f.deviceID.String()); err != nil {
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
	userToken, _, err := jwtMgr.IssueAccessToken(f.userID, nil, 1, 0)
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	f.userJWT = userToken
	return f, appPool
}

func TestAuthenticateHTTPDeviceTokenBinding(t *testing.T) {
	f, pool := seedHTTPAuthFixture(t)

	defaultCfg := httpDeviceAuthConfig{}
	withLoopback := httpDeviceAuthConfig{AllowLoopbackDeviceAuth: true}

	t.Run("header device token with matching workspace and source IP", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.RemoteAddr = f.wgIP + ":41000"
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		scope, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg)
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
		req.RemoteAddr = f.wgIP + ":41001"
		req.Header.Set(auth.HeaderAuthorization, "Bearer "+f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		scope, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg)
		if err != nil {
			t.Fatalf("authenticateHTTPViaJWT: %v", err)
		}
		if scope.DeviceID == nil || *scope.DeviceID != f.deviceID {
			t.Fatalf("scope device = %v, want %s", scope.DeviceID, f.deviceID)
		}
	})

	t.Run("device token from public host is rejected", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.RemoteAddr = "203.0.113.10:41002"
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("public source error = %v, want unauthenticated", err)
		}
	})

	t.Run("device token from mismatched mesh IP is rejected", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.RemoteAddr = "10.66.250.250:41003"
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("mismatched mesh IP error = %v, want unauthenticated", err)
		}
	})

	t.Run("loopback device token requires opt-in", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.RemoteAddr = "127.0.0.1:41004"
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("loopback without opt-in error = %v, want unauthenticated", err)
		}
		scope, err := authenticateHTTPViaJWT(req, f.jwt, pool, withLoopback)
		if err != nil {
			t.Fatalf("loopback with opt-in: %v", err)
		}
		if scope.DeviceID == nil || *scope.DeviceID != f.deviceID {
			t.Fatalf("scope device = %v, want %s", scope.DeviceID, f.deviceID)
		}
	})

	t.Run("trusted proxy headers resolve right-most forwarded hop", func(t *testing.T) {
		proxyCfg := httpDeviceAuthConfig{TrustedProxyHeaders: true}

		accepted, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		accepted.RemoteAddr = "127.0.0.1:41005"
		accepted.Header.Set("X-Forwarded-For", "203.0.113.20, "+f.wgIP)
		accepted.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		accepted.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())
		if _, err := authenticateHTTPViaJWT(accepted, f.jwt, pool, proxyCfg); err != nil {
			t.Fatalf("trusted proxy matching hop: %v", err)
		}

		spoofed, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		spoofed.RemoteAddr = "127.0.0.1:41006"
		spoofed.Header.Set("X-Forwarded-For", f.wgIP+", 203.0.113.21")
		spoofed.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		spoofed.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())
		if _, err := authenticateHTTPViaJWT(spoofed, f.jwt, pool, proxyCfg); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("spoofed left-most XFF error = %v, want unauthenticated", err)
		}
	})

	t.Run("user bearer token is not IP bound", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.RemoteAddr = "203.0.113.30:41007"
		req.Header.Set(auth.HeaderAuthorization, "Bearer "+f.userJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.wsID.String())

		scope, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg)
		if err != nil {
			t.Fatalf("user JWT from public source: %v", err)
		}
		if scope.UserID == nil || *scope.UserID != f.userID {
			t.Fatalf("scope user = %v, want %s", scope.UserID, f.userID)
		}
	})

	t.Run("device without workspace grant is rejected", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/v1/streams/sessions/x", nil)
		req.RemoteAddr = f.wgIP + ":41008"
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		req.Header.Set(auth.HeaderWorkspaceID, f.otherWS.String())

		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg); connect.CodeOf(err) != connect.CodePermissionDenied {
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
		req.RemoteAddr = f.wgIP + ":41009"
		req.Header.Set(auth.HeaderDeviceToken, f.deviceJWT)
		if _, err := authenticateHTTPViaJWT(req, f.jwt, pool, defaultCfg); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("revoked device error = %v, want unauthenticated", err)
		}
	})
}
