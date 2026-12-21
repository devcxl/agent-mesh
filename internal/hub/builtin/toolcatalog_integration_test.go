package builtin

import (
	"context"
	"sort"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

type catalogFixture struct {
	userID    uuid.UUID
	wsID      uuid.UUID
	otherUser uuid.UUID
	otherWS   uuid.UUID
	agentA    uuid.UUID
	agentB    uuid.UUID
	deviceA   uuid.UUID
	deviceB   uuid.UUID
	sessionA  uuid.UUID
	sessionB  uuid.UUID
	keys      map[string]string // logical name -> builtin_key
}

func seedCatalogFixture(t *testing.T, sysPool *pgxpool.Pool) catalogFixture {
	t.Helper()
	suffix := uuid.NewString()[:8]
	f := catalogFixture{
		userID: uuid.New(), wsID: uuid.New(), otherUser: uuid.New(), otherWS: uuid.New(),
		agentA: uuid.New(), agentB: uuid.New(), deviceA: uuid.New(), deviceB: uuid.New(),
		sessionA: uuid.New(), sessionB: uuid.New(),
		keys: map[string]string{
			"auto":      "cat_auto_" + suffix,
			"approval":  "cat_approval_" + suffix,
			"deny":      "cat_deny_" + suffix,
			"disabled":  "cat_disabled_" + suffix,
			"ungranted": "cat_ungranted_" + suffix,
			"other":     "cat_other_" + suffix,
			"otherws":   "cat_otherws_" + suffix,
		},
	}
	providerID, modelID := uuid.New(), uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Catalog Owner', 'owner'), ($3, $4, 'Catalog Other', 'owner')`,
			f.userID, "catalog-"+suffix+"@example.invalid",
			f.otherUser, "catalog-other-"+suffix+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_user_id) VALUES
			($1, 'catalog-ws', $3), ($2, 'catalog-other-ws', $4)`,
			f.wsID, f.otherWS, f.userID, f.otherUser); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
			($1, $3, 'owner'), ($2, $4, 'owner')`,
			f.wsID, f.otherWS, f.userID, f.otherUser); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			providerID, "catalog-provider-"+suffix); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, $3, 'Catalog Model', 8192, 2048)`,
			modelID, providerID, "catalog-model-"+suffix); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
			($1, $3, 'catalog-agent-a', $4, true), ($2, $3, 'catalog-agent-b', $4, false)`,
			f.agentA, f.agentB, f.wsID, modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO devices (id, device_fingerprint, name, device_type, status, owner_user_id) VALUES
			($1, $3, 'catalog-dev-a', 'server_node', 'online', $5),
			($2, $4, 'catalog-dev-b', 'server_node', 'online', $5)`,
			f.deviceA, f.deviceB, "cat-fp-a-"+suffix, "cat-fp-b-"+suffix, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id) VALUES
			($1, $3, 'execute', $4), ($2, $3, 'execute', $4)`,
			f.deviceA, f.deviceB, f.wsID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sessions (id, workspace_id, agent_id, device_id, max_budget_usd, status, execution_fencing_token) VALUES
			($1, $3, $4, $5, 5.000000, 'active', 3),
			($2, $3, $4, $6, 5.000000, 'active', 3)`,
			f.sessionA, f.sessionB, f.wsID, f.agentA, f.deviceA, f.deviceB); err != nil {
			return err
		}

		insertTool := func(ws uuid.UUID, key string, enabled bool) (uuid.UUID, error) {
			var id uuid.UUID
			err := tx.QueryRow(ctx, `
				INSERT INTO tools (id, workspace_id, name, description, tool_type, risk_level, execution_target, builtin_key, is_enabled)
				VALUES ($1, $2, $3, $4, 'builtin', 'moderate', 'hub', $5, $6)
				RETURNING id`,
				uuid.New(), ws, key, key, key, enabled).Scan(&id)
			return id, err
		}
		ids := make(map[string]uuid.UUID, len(f.keys))
		for logical, key := range f.keys {
			ws := f.wsID
			if logical == "otherws" {
				ws = f.otherWS
			}
			enabled := logical != "disabled"
			id, err := insertTool(ws, key, enabled)
			if err != nil {
				return err
			}
			ids[logical] = id
		}
		grant := func(agent uuid.UUID, logical, policy string) error {
			_, err := tx.Exec(ctx, `INSERT INTO agent_tools (agent_id, tool_id, approval_policy)
				VALUES ($1, $2, $3) ON CONFLICT (agent_id, tool_id) DO UPDATE SET approval_policy = EXCLUDED.approval_policy`,
				agent, ids[logical], policy)
			return err
		}
		for _, g := range []struct {
			agent   uuid.UUID
			logical string
			policy  string
		}{
			{f.agentA, "auto", "auto"},
			{f.agentA, "approval", "require_approval"},
			{f.agentA, "deny", "deny"},
			{f.agentA, "disabled", "auto"},
			{f.agentB, "other", "auto"},
		} {
			if err := grant(g.agent, g.logical, g.policy); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed catalog fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id IN ($1, $2)`, f.wsID, f.otherWS)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id IN ($1, $2)`, f.deviceA, f.deviceB)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE provider_id = $1`, providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id IN ($1, $2)`, f.userID, f.otherUser)
			return nil
		})
	})
	return f
}

func catalogKeys(resp *toolv1.ListBuiltinCatalogResponse, keys map[string]string) map[string]*toolv1.BuiltinToolSpec {
	want := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		want[key] = struct{}{}
	}
	out := make(map[string]*toolv1.BuiltinToolSpec)
	for _, tool := range resp.GetTools() {
		if _, ok := want[tool.GetBuiltinKey()]; ok {
			out[tool.GetBuiltinKey()] = tool
		}
	}
	return out
}

func TestListBuiltinCatalogSessionScopeIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedCatalogFixture(t, sysPool)
	exec, err := NewExecutor(appPool, nil, WithSkipDefaultHandlers())
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}

	devScope := func(dev uuid.UUID) db.Scope {
		ws := f.wsID
		return db.Scope{DeviceID: &dev, WorkspaceID: &ws}
	}
	userScope := db.Scope{UserID: &f.userID, WorkspaceID: &f.wsID}
	list := func(ctx context.Context, sessionID string, target toolv1.ExecutionTarget) (*toolv1.ListBuiltinCatalogResponse, error) {
		resp, err := exec.ListBuiltinCatalog(ctx, connect.NewRequest(&toolv1.ListBuiltinCatalogRequest{
			WorkspaceId:     f.wsID.String(),
			SessionId:       sessionID,
			ExecutionTarget: target,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}

	t.Run("device session catalog is agent and workspace scoped", func(t *testing.T) {
		ctx := auth.WithScope(context.Background(), devScope(f.deviceA))
		resp, err := list(ctx, f.sessionA.String(), toolv1.ExecutionTarget_EXECUTION_TARGET_HUB)
		if err != nil {
			t.Fatalf("ListBuiltinCatalog: %v", err)
		}
		got := catalogKeys(resp, f.keys)
		keys := make([]string, 0, len(got))
		for key := range got {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		want := []string{f.keys["approval"], f.keys["auto"]}
		sort.Strings(want)
		if len(keys) != len(want) || keys[0] != want[0] || keys[1] != want[1] {
			t.Fatalf("catalog keys = %v, want %v", keys, want)
		}
		if p := got[f.keys["auto"]].GetApprovalPolicy(); p != "auto" {
			t.Fatalf("auto approval policy = %q, want auto", p)
		}
		if p := got[f.keys["approval"]].GetApprovalPolicy(); p != "require_approval" {
			t.Fatalf("approval policy = %q, want require_approval", p)
		}
	})

	t.Run("user session catalog matches device session scope", func(t *testing.T) {
		ctx := auth.WithScope(context.Background(), userScope)
		resp, err := list(ctx, f.sessionA.String(), toolv1.ExecutionTarget_EXECUTION_TARGET_HUB)
		if err != nil {
			t.Fatalf("ListBuiltinCatalog as user: %v", err)
		}
		got := catalogKeys(resp, f.keys)
		if len(got) != 2 {
			t.Fatalf("user catalog keys = %+v, want 2", got)
		}
		if _, ok := got[f.keys["auto"]]; !ok {
			t.Fatalf("user catalog missing auto tool: %+v", got)
		}
	})

	t.Run("unscoped catalog preserves existing full workspace view", func(t *testing.T) {
		ctx := auth.WithScope(context.Background(), userScope)
		resp, err := list(ctx, "", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB)
		if err != nil {
			t.Fatalf("unscoped ListBuiltinCatalog: %v", err)
		}
		got := catalogKeys(resp, f.keys)
		// enabled workspace-visible tools: auto, approval, deny, ungranted, other
		if len(got) != 5 {
			t.Fatalf("unscoped catalog keys = %d (%+v), want 5", len(got), got)
		}
		if got[f.keys["auto"]].GetApprovalPolicy() != "" {
			t.Fatalf("unscoped approval policy should be empty, got %q", got[f.keys["auto"]].GetApprovalPolicy())
		}
	})

	t.Run("legacy X-Session-Id header is scoped the same way", func(t *testing.T) {
		ctx := auth.WithScope(context.Background(), devScope(f.deviceA))
		req := connect.NewRequest(&toolv1.ListBuiltinCatalogRequest{
			WorkspaceId:     f.wsID.String(),
			ExecutionTarget: toolv1.ExecutionTarget_EXECUTION_TARGET_HUB,
		})
		req.Header().Set("X-Session-Id", f.sessionA.String())
		resp, err := exec.ListBuiltinCatalog(ctx, req)
		if err != nil {
			t.Fatalf("ListBuiltinCatalog with header: %v", err)
		}
		got := catalogKeys(resp.Msg, f.keys)
		if len(got) != 2 {
			t.Fatalf("header-scoped catalog keys = %+v, want 2", got)
		}
	})

	t.Run("cross-device session is rejected", func(t *testing.T) {
		ctx := auth.WithScope(context.Background(), devScope(f.deviceA))
		_, err := list(ctx, f.sessionB.String(), toolv1.ExecutionTarget_EXECUTION_TARGET_HUB)
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("cross-device session error = %v, want PermissionDenied", err)
		}
	})

	t.Run("session in another workspace is rejected or hidden", func(t *testing.T) {
		ctx := auth.WithScope(context.Background(), devScope(f.deviceA))
		_, err := list(ctx, uuid.New().String(), toolv1.ExecutionTarget_EXECUTION_TARGET_HUB)
		if connect.CodeOf(err) != connect.CodeNotFound && connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("unknown session error = %v, want NotFound/PermissionDenied", err)
		}
	})

	t.Run("session scope requires workspace and matching header", func(t *testing.T) {
		dev := f.deviceA
		ctx := auth.WithScope(context.Background(), db.Scope{DeviceID: &dev})
		_, err := exec.ListBuiltinCatalog(ctx, connect.NewRequest(&toolv1.ListBuiltinCatalogRequest{
			SessionId: f.sessionA.String(),
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("missing workspace error = %v, want InvalidArgument", err)
		}
		req := connect.NewRequest(&toolv1.ListBuiltinCatalogRequest{
			WorkspaceId: f.wsID.String(),
			SessionId:   f.sessionA.String(),
		})
		req.Header().Set("X-Session-Id", f.sessionB.String())
		_, err = exec.ListBuiltinCatalog(auth.WithScope(context.Background(), devScope(f.deviceA)), req)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("mismatched session header error = %v, want InvalidArgument", err)
		}
	})
}
