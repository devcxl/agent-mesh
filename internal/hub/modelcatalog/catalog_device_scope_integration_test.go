package modelcatalog_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
)

func TestCatalogDeviceReadScopeIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ownerID := uuid.New()
	wsA, wsB := uuid.New(), uuid.New()
	deviceGranted, deviceNoGrant := uuid.New(), uuid.New()
	globalProviderID, wsAProviderID, wsBProviderID := uuid.New(), uuid.New(), uuid.New()
	globalModelID, wsAModelID, wsBModelID := uuid.New(), uuid.New(), uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status)
			VALUES ($1, $2, 'Catalog Device Scope Owner', 'owner', 'active')`,
			ownerID, "cat-dev-scope-"+ownerID.String()[:8]+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, $3, $5, 'team'),
				($2, $4, $5, 'team')`,
			wsA, wsB,
			"cat-dev-scope-a-"+wsA.String()[:8],
			"cat-dev-scope-b-"+wsB.String()[:8],
			ownerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $3, 'owner')`,
			wsA, wsB, ownerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'cat-dev-granted', 'server_node', $5),
				($2, $4, 'cat-dev-no-grant', 'server_node', $5)`,
			deviceGranted, deviceNoGrant,
			"fp-cat-dev-granted-"+deviceGranted.String(),
			"fp-cat-dev-no-grant-"+deviceNoGrant.String(),
			ownerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
			VALUES ($1, $2, 'read_only', $3)`,
			deviceGranted, wsA, ownerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, workspace_id, name, provider_type, base_url, is_enabled) VALUES
				($1, NULL, $4, 'openai_compatible', 'https://global.example.invalid', true),
				($2, $5, $6, 'openai_compatible', 'https://ws-a.example.invalid', true),
				($3, $7, $8, 'openai_compatible', 'https://ws-b.example.invalid', true)`,
			globalProviderID, wsAProviderID, wsBProviderID,
			"cat-dev-global-"+uuid.NewString()[:8],
			wsA, "cat-dev-ws-a-"+uuid.NewString()[:8],
			wsB, "cat-dev-ws-b-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, is_enabled) VALUES
				($1, $4, $7, 'Global Model', 4096, 1024, true),
				($2, $5, $8, 'WS A Model', 4096, 1024, true),
				($3, $6, $9, 'WS B Model', 4096, 1024, true)`,
			globalModelID, wsAModelID, wsBModelID,
			globalProviderID, wsAProviderID, wsBProviderID,
			"cat-dev-global-"+uuid.NewString()[:8],
			"cat-dev-ws-a-"+uuid.NewString()[:8],
			"cat-dev-ws-b-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed catalog device scope fixture: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = ANY($1)`,
				[]uuid.UUID{globalProviderID, wsAProviderID, wsBProviderID})
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`,
				[]uuid.UUID{deviceGranted, deviceNoGrant})
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{wsA, wsB})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, ownerID)
			return nil
		})
	})

	svc, err := modelcatalog.NewService(appPool)
	if err != nil {
		t.Fatalf("modelcatalog.NewService: %v", err)
	}

	listProviderIDs := func(scope db.Scope, workspaceID string, includeGlobal *bool) (map[uuid.UUID]bool, error) {
		resp, err := svc.ListModelProviders(auth.WithScope(ctx, scope), connect.NewRequest(&hubv1.ListModelProvidersRequest{
			WorkspaceId:   workspaceID,
			IncludeGlobal: includeGlobal,
			PageSize:      200,
		}))
		if err != nil {
			return nil, err
		}
		out := make(map[uuid.UUID]bool, len(resp.Msg.GetProviders()))
		for _, provider := range resp.Msg.GetProviders() {
			out[uuid.MustParse(provider.GetId())] = true
		}
		return out, nil
	}
	listModelIDs := func(scope db.Scope, workspaceID string, includeGlobal *bool) (map[uuid.UUID]bool, error) {
		resp, err := svc.ListModels(auth.WithScope(ctx, scope), connect.NewRequest(&hubv1.ListModelsRequest{
			WorkspaceId:   workspaceID,
			IncludeGlobal: includeGlobal,
			PageSize:      200,
		}))
		if err != nil {
			return nil, err
		}
		out := make(map[uuid.UUID]bool, len(resp.Msg.GetModels()))
		for _, model := range resp.Msg.GetModels() {
			out[uuid.MustParse(model.GetId())] = true
		}
		return out, nil
	}
	assertCatalogVisibility := func(t *testing.T, scope db.Scope, workspaceID string, includeGlobal *bool, wantGlobal, wantA, wantB bool) {
		t.Helper()
		providers, err := listProviderIDs(scope, workspaceID, includeGlobal)
		if err != nil {
			t.Fatalf("ListModelProviders: %v", err)
		}
		models, err := listModelIDs(scope, workspaceID, includeGlobal)
		if err != nil {
			t.Fatalf("ListModels: %v", err)
		}
		assertPresence := func(kind string, got map[uuid.UUID]bool, id uuid.UUID, want bool) {
			t.Helper()
			if got[id] != want {
				t.Fatalf("%s %s presence = %v, want %v", kind, id, got[id], want)
			}
		}
		assertPresence("global provider", providers, globalProviderID, wantGlobal)
		assertPresence("wsA provider", providers, wsAProviderID, wantA)
		assertPresence("wsB provider", providers, wsBProviderID, wantB)
		assertPresence("global model", models, globalModelID, wantGlobal)
		assertPresence("wsA model", models, wsAModelID, wantA)
		assertPresence("wsB model", models, wsBModelID, wantB)
	}

	includeGlobalFalse := false
	includeGlobalTrue := true

	t.Run("device without workspace sees only granted workspaces and globals", func(t *testing.T) {
		deviceScope := db.Scope{DeviceID: &deviceGranted}
		assertCatalogVisibility(t, deviceScope, "", nil, true, true, false)
		assertCatalogVisibility(t, deviceScope, "", &includeGlobalTrue, true, true, false)
		assertCatalogVisibility(t, deviceScope, "", &includeGlobalFalse, false, true, false)
	})

	t.Run("device with no workspace grants sees only globals", func(t *testing.T) {
		deviceScope := db.Scope{DeviceID: &deviceNoGrant}
		assertCatalogVisibility(t, deviceScope, "", nil, true, false, false)
		assertCatalogVisibility(t, deviceScope, "", &includeGlobalFalse, false, false, false)
	})

	t.Run("device with workspace scope stays inside granted workspace", func(t *testing.T) {
		deviceWsScope := db.Scope{DeviceID: &deviceGranted, WorkspaceID: &wsA}
		assertCatalogVisibility(t, deviceWsScope, "", nil, true, true, false)
		assertCatalogVisibility(t, deviceWsScope, wsA.String(), &includeGlobalFalse, false, true, false)

		_, err := listProviderIDs(deviceWsScope, wsB.String(), nil)
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("device cross-workspace ListModelProviders error = %v, want PermissionDenied", err)
		}
		_, err = listModelIDs(deviceWsScope, wsB.String(), nil)
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("device cross-workspace ListModels error = %v, want PermissionDenied", err)
		}
	})

	t.Run("user and admin paths keep existing workspace and global semantics", func(t *testing.T) {
		userWsScope := db.Scope{UserID: &ownerID, WorkspaceID: &wsA}
		assertCatalogVisibility(t, userWsScope, "", nil, true, true, false)
		assertCatalogVisibility(t, userWsScope, "", &includeGlobalFalse, false, true, false)

		// Owner with no workspace can read its member workspaces plus globals.
		userAllScope := db.Scope{UserID: &ownerID}
		assertCatalogVisibility(t, userAllScope, "", nil, true, true, true)

		// Owner can explicitly target either owned workspace.
		assertCatalogVisibility(t, userAllScope, wsB.String(), &includeGlobalFalse, false, false, true)
	})
}
