package admin_test

import (
	"context"
	"fmt"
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
	modelID       uuid.UUID

	usageSessionA     uuid.UUID
	usageSessionB     uuid.UUID
	usageSessionOther uuid.UUID
	usageMessageA1    uuid.UUID
	usageMessageA2    uuid.UUID
	usageMessageB1    uuid.UUID
	usageMessageB2    uuid.UUID
	usageMessageOther uuid.UUID
	usageDelegation   uuid.UUID

	memoryVerified   uuid.UUID
	memoryUnverified uuid.UUID
	memorySuperseded uuid.UUID
	memoryGlobal     uuid.UUID
	memoryOther      uuid.UUID

	deviceGranted uuid.UUID
	deviceRevoked uuid.UUID
	deviceForeign uuid.UUID

	deviceFingerprint string
	pskSecretID       string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	sysPool, appPool := db.OpenTestPools(t)
	// The fixture seeds a synthetic WireGuard PSK secret (not encrypted with the
	// vault KEK). Hold the global secrets lock so vault key rotation in another
	// package cannot observe it and fail decryption.
	db.LockSecretsGlobal(t, sysPool)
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
	f.modelID = modelID
	f.agentID, f.globalAgentID = uuid.New(), uuid.New()
	f.deviceGranted, f.deviceRevoked, f.deviceForeign = uuid.New(), uuid.New(), uuid.New()
	f.deviceFingerprint = "admin-phase-a-fingerprint-" + uuid.NewString()
	pskID := uuid.New()
	f.pskSecretID = pskID.String()

	f.wsAdmin, f.member, f.viewer, f.outsider = uuid.New(), uuid.New(), uuid.New(), uuid.New()

	f.usageSessionA, f.usageSessionB, f.usageSessionOther = uuid.New(), uuid.New(), uuid.New()
	f.usageMessageA1, f.usageMessageA2 = uuid.New(), uuid.New()
	f.usageMessageB1, f.usageMessageB2 = uuid.New(), uuid.New()
	f.usageMessageOther = uuid.New()
	f.usageDelegation = uuid.New()
	f.memoryVerified, f.memoryUnverified = uuid.New(), uuid.New()
	f.memorySuperseded, f.memoryGlobal, f.memoryOther = uuid.New(), uuid.New(), uuid.New()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Delete the synthetic PSK in its own transaction first: the row is not
		// KEK-encrypted, and a later cleanup failure must not leave it visible to
		// vault rotation in another package.
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, pskID)
			return err
		}); err != nil {
			t.Logf("cleanup fixture secrets: %v", err)
		}
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			steps := []struct {
				name string
				sql  string
				args []any
			}{
				{"global memory", `DELETE FROM memories WHERE id = $1`, []any{f.memoryGlobal}},
				{"workspaces", `DELETE FROM workspaces WHERE id = ANY($1::uuid[])`, []any{[]uuid.UUID{f.ws, f.otherWS}}},
				{"agents", `DELETE FROM agents WHERE id = ANY($1::uuid[])`, []any{[]uuid.UUID{f.agentID, f.globalAgentID}}},
				{"devices", `DELETE FROM devices WHERE id = ANY($1::uuid[])`, []any{[]uuid.UUID{f.deviceGranted, f.deviceRevoked, f.deviceForeign}}},
				{"models", `DELETE FROM models WHERE id = $1`, []any{modelID}},
				{"model providers", `DELETE FROM model_providers WHERE id = $1`, []any{providerID}},
				{"users", `DELETE FROM users WHERE id = ANY($1::uuid[])`, []any{[]uuid.UUID{f.owner, f.wsAdmin, f.member, f.viewer, f.outsider}}},
			}
			for _, step := range steps {
				if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
					return fmt.Errorf("%s: %w", step.name, err)
				}
			}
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
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_endpoints (device_id, service_type, protocol, port, health_status, last_health_check_at)
			VALUES ($1, 'agent_runtime', 'grpc', 5010, 'healthy', now())`,
			f.deviceGranted); err != nil {
			return err
		}

		// Budget period is widened so the seeded sessions (2h/26h old) are
		// deterministically inside the default usage window.
		if _, err := tx.Exec(ctx, `
			UPDATE workspaces
			SET monthly_budget_usd = 10.000000,
			    budget_period_start = now() - interval '10 days',
			    budget_period_spent_usd = 2.000000
			WHERE id = $1`, f.ws); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE workspaces SET monthly_budget_usd = 5.000000 WHERE id = $1`, f.otherWS); err != nil {
			return err
		}

		sessions := []struct {
			id       uuid.UUID
			ws       uuid.UUID
			agent    uuid.UUID
			spent    string
			reserved string
			created  string
		}{
			{f.usageSessionA, f.ws, f.agentID, "1.500000", "0.200000", "now() - interval '2 hours'"},
			{f.usageSessionB, f.ws, f.globalAgentID, "0.500000", "0.000000", "now() - interval '26 hours'"},
			{f.usageSessionOther, f.otherWS, f.globalAgentID, "9.000000", "0.000000", "now() - interval '2 hours'"},
		}
		for _, s := range sessions {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`
				INSERT INTO sessions (
					id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
					reserved_budget_usd, status, created_at, updated_at
				) VALUES ($1, $2, $3, 'Admin Phase B1 usage', 5.000000, $4, $5, 'completed', %s, %s)`,
				s.created, s.created),
				s.id, s.ws, s.agent, s.spent, s.reserved); err != nil {
				return err
			}
		}

		messages := []struct {
			id      uuid.UUID
			session uuid.UUID
			cost    string
			status  string
			settled bool
			created string
			input   int
			output  int
		}{
			{f.usageMessageA1, f.usageSessionA, "1.000000", "completed", true, "now() - interval '2 hours'", 100, 50},
			{f.usageMessageA2, f.usageSessionA, "0.500000", "completed", true, "now() - interval '1 hour'", 20, 10},
			{f.usageMessageB1, f.usageSessionB, "0.400000", "completed", true, "now() - interval '26 hours'", 30, 20},
			{f.usageMessageB2, f.usageSessionB, "0.100000", "streaming", false, "now() - interval '25 hours'", 7, 3},
			{f.usageMessageOther, f.usageSessionOther, "9.000000", "completed", true, "now() - interval '2 hours'", 900, 400},
		}
		for _, m := range messages {
			settled := "NULL"
			if m.settled {
				settled = m.created
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`
				INSERT INTO messages (
					id, session_id, device_id, model_id, role, status, token_usage,
					cost_usd, created_at, settled_at
				) VALUES ($1, $2, $3, $4, 'assistant', $5,
					jsonb_build_object('input', $6::bigint, 'output', $7::bigint), $8, %s, %s)`,
				m.created, settled),
				m.id, m.session, f.deviceGranted, modelID, m.status, m.input, m.output, m.cost); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO agent_delegations (
				id, workspace_id, parent_session_id, child_session_id,
				source_agent_id, source_device_id, target_agent_id, target_device_id,
				budget_limit_usd, spent_usd, reserved_budget_usd, status,
				created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $6, 2.000000, 0.300000, 0.050000,
				'completed', now() - interval '90 minutes', now() - interval '80 minutes')`,
			f.usageDelegation, f.ws, f.usageSessionA, f.usageSessionB,
			f.agentID, f.deviceGranted, f.globalAgentID); err != nil {
			return err
		}

		memories := []struct {
			id         uuid.UUID
			ws         *uuid.UUID
			memoryType string
			content    string
			importance int
			confidence float64
			trust      string
			superseded *uuid.UUID
			embedded   bool
			created    string
		}{
			{f.memoryVerified, &f.ws, "procedural", "admin fixture: postgres backup runbook", 8, 0.9, "verified", nil, true, "now() - interval '3 hours'"},
			{f.memoryUnverified, &f.ws, "fact", "admin fixture: deploy window is friday", 5, 0.6, "unverified", nil, false, "now() - interval '2 hours'"},
			{f.memorySuperseded, &f.ws, "fact", "admin fixture: old deployment note", 3, 0.5, "unverified", &f.memoryVerified, false, "now() - interval '4 hours'"},
			{f.memoryGlobal, nil, "fact", "admin fixture: global policy always run tests", 9, 0.95, "verified", nil, false, "now() - interval '5 hours'"},
			{f.memoryOther, &f.otherWS, "procedural", "admin fixture other workspace: postgres backup", 7, 0.8, "verified", nil, false, "now() - interval '3 hours'"},
		}
		for _, m := range memories {
			embedding := "NULL"
			modelCode := "NULL"
			modelIDParam := "NULL"
			embeddingStatus := "'pending'"
			attemptedAt := "NULL"
			if m.embedded {
				embedding = "array_fill(0.01::real, ARRAY[1536])::vector"
				modelCode = "'" + "phase-a-model-" + modelID.String() + "'"
				modelIDParam = "'" + modelID.String() + "'"
				embeddingStatus = "'ready'"
				attemptedAt = "now()"
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`
				INSERT INTO memories (
					id, workspace_id, memory_type, content, embedding, importance,
					confidence, superseded_by_id, embedding_model_id, embedding_model_code,
					trust_level, embedding_status, embedding_attempted_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, %s, $5, $6, $7, %s, %s, $8, %s, %s, %s, %s)`,
				embedding, modelIDParam, modelCode, embeddingStatus, attemptedAt, m.created, m.created),
				m.id, m.ws, m.memoryType, m.content, m.importance, m.confidence, m.superseded, m.trust); err != nil {
				return err
			}
		}
		return nil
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
