package admin_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/admin"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// fixture provisions a real PostgreSQL tenant with two workspaces, four
// workspace roles, granted/revoked/foreign devices, and workspace/global agents.
type fixture struct {
	t   *testing.T
	sys *pgxpool.Pool
	app *pgxpool.Pool

	adminSvc *admin.Service
	authSvc  *auth.Service

	owner    uuid.UUID // system owner + workspace owner
	wsAdmin  uuid.UUID // system member + workspace admin
	member   uuid.UUID // system member + workspace member
	viewer   uuid.UUID // system member + workspace viewer
	outsider uuid.UUID // system member + owner of another workspace

	ws      uuid.UUID
	otherWS uuid.UUID

	agentID       uuid.UUID
	globalAgentID uuid.UUID

	deviceGranted uuid.UUID
	deviceRevoked uuid.UUID
	deviceForeign uuid.UUID

	deviceFingerprint string
	pskSecretID       string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	sysPool, appPool := db.OpenTestPools(t)
	f := &fixture{t: t, sys: sysPool, app: appPool}

	ownerEmail := "admin-phase-a-owner-" + uuid.NewString() + "@example.invalid"
	boot, err := auth.Bootstrap(context.Background(), sysPool, auth.BootstrapOptions{
		OwnerEmail:       ownerEmail,
		OwnerDisplayName: "Admin Phase A Owner",
		OwnerPassword:    "phase-a-owner-" + uuid.NewString(),
		WorkspaceName:    "Admin Phase A",
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	f.owner = boot.UserID
	f.ws = boot.WorkspaceID
	f.otherWS = uuid.New()

	jwtMgr, err := auth.NewJWTManager([]byte("admin-phase-a-jwt-" + uuid.NewString()))
	if err != nil {
		t.Fatalf("jwt manager: %v", err)
	}
	f.authSvc, err = auth.NewService(appPool, jwtMgr)
	if err != nil {
		t.Fatalf("auth service: %v", err)
	}
	f.adminSvc, err = admin.NewService(appPool)
	if err != nil {
		t.Fatalf("admin service: %v", err)
	}

	providerID, modelID := uuid.New(), uuid.New()
	f.agentID, f.globalAgentID = uuid.New(), uuid.New()
	f.deviceGranted, f.deviceRevoked, f.deviceForeign = uuid.New(), uuid.New(), uuid.New()
	f.deviceFingerprint = "admin-phase-a-fingerprint-" + uuid.NewString()
	pskID := uuid.New()
	f.pskSecretID = pskID.String()

	f.wsAdmin, f.member, f.viewer, f.outsider = uuid.New(), uuid.New(), uuid.New(), uuid.New()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1::uuid[])`, []uuid.UUID{f.ws, f.otherWS})
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = ANY($1::uuid[])`, []uuid.UUID{f.agentID, f.globalAgentID})
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1::uuid[])`, []uuid.UUID{f.deviceGranted, f.deviceRevoked, f.deviceForeign})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, pskID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1::uuid[])`,
				[]uuid.UUID{f.owner, f.wsAdmin, f.member, f.viewer, f.outsider})
			return nil
		}); err != nil {
			t.Logf("cleanup fixture: %v", err)
		}
	})

	err = db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		users := []struct {
			id   uuid.UUID
			role string
		}{
			{f.wsAdmin, "member"},
			{f.member, "member"},
			{f.viewer, "member"},
			{f.outsider, "member"},
		}
		for _, u := range users {
			if _, err := tx.Exec(ctx, `
				INSERT INTO users (id, email, display_name, system_role, status, auth_provider)
				VALUES ($1, $2, $3, $4, 'active', 'local')`,
				u.id, u.id.String()+"@example.invalid", "Admin Phase A "+u.id.String()[:8], u.role); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
			VALUES ($1, 'Admin Phase A Other', $2, 'team')`,
			f.otherWS, f.outsider); err != nil {
			return err
		}
		members := []struct {
			ws   uuid.UUID
			user uuid.UUID
			role string
		}{
			{f.ws, f.wsAdmin, "admin"},
			{f.ws, f.member, "member"},
			{f.ws, f.viewer, "viewer"},
			{f.otherWS, f.outsider, "owner"},
		}
		for _, m := range members {
			if _, err := tx.Exec(ctx, `
				INSERT INTO workspace_members (workspace_id, user_id, role)
				VALUES ($1, $2, $3)`, m.ws, m.user, m.role); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			providerID, "phase-a-provider-"+providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, $3, 'Phase A Model', 8192, 2048)`,
			modelID, providerID, "phase-a-model-"+modelID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default, system_prompt)
			VALUES ($1, $2, 'phase-a-agent', $3, true, 'workspace prompt')`,
			f.agentID, f.ws, modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, NULL, $2, $3, false)`,
			f.globalAgentID, "phase-a-global-"+f.globalAgentID.String(), modelID); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO secrets (id, workspace_id, name, secret_type, encrypted_value, iv_nonce)
			VALUES ($1, NULL, $2, 'wg_preshared_key', '\x00'::bytea, '\x00'::bytea)`,
			pskID, "phase-a-psk-"+pskID.String()); err != nil {
			return err
		}
		devices := []struct {
			id          uuid.UUID
			name        string
			status      string
			fingerprint string
			psk         *uuid.UUID
		}{
			{f.deviceGranted, "phase-a-granted", "online", f.deviceFingerprint, &pskID},
			{f.deviceRevoked, "phase-a-revoked", "revoked", "admin-phase-a-revoked-" + uuid.NewString(), nil},
			{f.deviceForeign, "phase-a-foreign", "online", "admin-phase-a-foreign-" + uuid.NewString(), nil},
		}
		for _, d := range devices {
			if _, err := tx.Exec(ctx, `
				INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, status, owner_user_id, wg_psk_secret_id, last_seen_at)
				VALUES ($1, $2, $3, 'server_node', 'worker_node', $4, $5, $6, now())`,
				d.id, d.fingerprint, d.name, d.status, f.owner, d.psk); err != nil {
				return err
			}
		}
		grants := []struct {
			device uuid.UUID
			ws     uuid.UUID
		}{
			{f.deviceGranted, f.ws},
			{f.deviceRevoked, f.ws},
			{f.deviceForeign, f.otherWS},
		}
		for _, g := range grants {
			if _, err := tx.Exec(ctx, `
				INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
				VALUES ($1, $2, 'execute', $3)`, g.device, g.ws, f.owner); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO device_endpoints (device_id, service_type, protocol, port, health_status, last_health_check_at)
			VALUES ($1, 'agent_runtime', 'grpc', 5010, 'healthy', now())`,
			f.deviceGranted)
		return err
	})
	if err != nil {
		t.Fatalf("seed fixture: %v", err)
	}

	return f
}

func (f *fixture) ctxFor(userID uuid.UUID, wsID *uuid.UUID) context.Context {
	uid := userID
	p := auth.Principal{UserID: &uid, IsUser: true}
	if wsID != nil {
		wid := *wsID
		p.WorkspaceID = &wid
	}
	return auth.ContextWithPrincipal(context.Background(), p)
}

func (f *fixture) insertSession(t *testing.T, wsID uuid.UUID, status string) uuid.UUID {
	t.Helper()
	sessionID := uuid.New()
	err := db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, status)
			VALUES ($1, $2, $3, $4)`, sessionID, wsID, f.agentID, status)
		return err
	})
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	return sessionID
}
