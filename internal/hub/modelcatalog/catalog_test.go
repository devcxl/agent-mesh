package modelcatalog_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestModelPricingFixedPointParsing(t *testing.T) {
	t.Run("parses and encodes exact 6-dp micro-dollars without float64", func(t *testing.T) {
		p, err := modelcatalog.ParseModelPricing(&hubv1.ModelPricing{
			InputUsd:      "3",
			OutputUsd:     "15.25",
			CacheReadUsd:  "0.300000",
			CacheWriteUsd: "3.750001",
		})
		if err != nil {
			t.Fatalf("ParseModelPricing: %v", err)
		}
		if p.InputUSD != protocol.USDAmount(3*protocol.MicrosPerUSD) ||
			p.OutputUSD != 15_250_000 ||
			p.CacheReadUSD != 300_000 ||
			p.CacheWriteUSD != 3_750_001 {
			t.Fatalf("unexpected micros: %+v", p)
		}

		raw, err := modelcatalog.EncodePricingJSON(p)
		if err != nil {
			t.Fatalf("EncodePricingJSON: %v", err)
		}
		decoded, err := modelcatalog.DecodePricingJSON(raw)
		if err != nil {
			t.Fatalf("DecodePricingJSON: %v", err)
		}
		if decoded.GetInputUsd() != "3.000000" ||
			decoded.GetOutputUsd() != "15.250000" ||
			decoded.GetCacheReadUsd() != "0.300000" ||
			decoded.GetCacheWriteUsd() != "3.750001" {
			t.Fatalf("unexpected decoded pricing: %+v", decoded)
		}
	})

	t.Run("decodes numeric JSON tokens via pgtype.Numeric without float64", func(t *testing.T) {
		raw := []byte(`{"input": 2.5, "output": "10.000001", "cache_read": 0.125}`)
		decoded, err := modelcatalog.DecodePricingJSON(raw)
		if err != nil {
			t.Fatalf("DecodePricingJSON numeric: %v", err)
		}
		if decoded.GetInputUsd() != "2.500000" ||
			decoded.GetOutputUsd() != "10.000001" ||
			decoded.GetCacheReadUsd() != "0.125000" ||
			decoded.GetCacheWriteUsd() != "0.000000" {
			t.Fatalf("unexpected decoded pricing: %+v", decoded)
		}
	})

	invalidCases := []struct {
		name    string
		pricing *hubv1.ModelPricing
	}{
		{"negative input", &hubv1.ModelPricing{InputUsd: "-0.000001"}},
		{"more than 6 decimal places", &hubv1.ModelPricing{OutputUsd: "0.0000001"}},
		{"NaN", &hubv1.ModelPricing{InputUsd: "NaN"}},
		{"Inf", &hubv1.ModelPricing{InputUsd: "Inf"}},
		{"scientific notation", &hubv1.ModelPricing{InputUsd: "1e-6"}},
		{"exceeds NUMERIC(18,6)", &hubv1.ModelPricing{InputUsd: "1000000000000.000000"}},
	}
	for _, tc := range invalidCases {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			if _, err := modelcatalog.ParseModelPricing(tc.pricing); !errors.Is(err, modelcatalog.ErrInvalidPricing) {
				t.Fatalf("got %v, want ErrInvalidPricing", err)
			}
		})
	}
}

func TestMapPGErrorAndConnectMapping(t *testing.T) {
	t.Run("00004 device_endpoint_id ON DELETE RESTRICT maps to ErrDeviceEndpointInUse", func(t *testing.T) {
		pgErr := &pgconn.PgError{
			Code:           "23503",
			Message:        `update or delete on table "device_endpoints" violates foreign key constraint "model_providers_device_endpoint_id_fkey" on table "model_providers"`,
			Detail:         `Key (id)=(...) is still referenced from table "model_providers".`,
			TableName:      "device_endpoints",
			ConstraintName: "model_providers_device_endpoint_id_fkey",
		}
		mapped := modelcatalog.MapPGError(pgErr)
		if !errors.Is(mapped, modelcatalog.ErrDeviceEndpointInUse) {
			t.Fatalf("got %v, want ErrDeviceEndpointInUse", mapped)
		}
		if connect.CodeOf(modelcatalog.ToConnectError(mapped)) != connect.CodeFailedPrecondition {
			t.Fatalf("connect code = %v, want FailedPrecondition", connect.CodeOf(modelcatalog.ToConnectError(mapped)))
		}
	})

	t.Run("missing device_endpoint_id on upsert maps to ErrDeviceEndpointNotFound", func(t *testing.T) {
		pgErr := &pgconn.PgError{
			Code:           "23503",
			Message:        `insert or update on table "model_providers" violates foreign key constraint "model_providers_device_endpoint_id_fkey"`,
			TableName:      "model_providers",
			ConstraintName: "model_providers_device_endpoint_id_fkey",
		}
		mapped := modelcatalog.MapPGError(pgErr)
		if !errors.Is(mapped, modelcatalog.ErrDeviceEndpointNotFound) {
			t.Fatalf("got %v, want ErrDeviceEndpointNotFound", mapped)
		}
		if connect.CodeOf(modelcatalog.ToConnectError(mapped)) != connect.CodeInvalidArgument {
			t.Fatalf("connect code = %v, want InvalidArgument", connect.CodeOf(modelcatalog.ToConnectError(mapped)))
		}
	})

	t.Run("00008 cross-workspace secret reference maps to ErrCrossWorkspaceSecret", func(t *testing.T) {
		pgErr := &pgconn.PgError{
			Code:    "23503",
			Message: `cross-workspace reference to secrets.00000000-0000-0000-0000-000000000001 (target ws=..., row ws=<NULL>)`,
		}
		mapped := modelcatalog.MapPGError(pgErr)
		if !errors.Is(mapped, modelcatalog.ErrCrossWorkspaceSecret) {
			t.Fatalf("got %v, want ErrCrossWorkspaceSecret", mapped)
		}
	})
}

func TestCatalogValidationAndVaultCompositionUnit(t *testing.T) {
	catSvc, err := modelcatalog.NewService(&pgxpool.Pool{})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	key := make([]byte, vault.KEKSize)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kr, err := vault.NewKeyring("v1", key)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	vaultSvc, err := vault.NewService(&pgxpool.Pool{}, kr)
	if err != nil {
		t.Fatalf("vault.NewService: %v", err)
	}

	var handler hubv1connect.VaultServiceHandler = vault.NewVaultServiceHandler(vaultSvc, catSvc)

	// Unauthenticated request fails closed.
	_, err = handler.ListModelProviders(context.Background(), connect.NewRequest(&hubv1.ListModelProvidersRequest{}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("got %v, want CodeUnauthenticated", err)
	}

	// Rejects missing base_url and device_endpoint_id.
	ownerID := uuid.New()
	authCtx := auth.WithScope(context.Background(), db.Scope{UserID: &ownerID})
	_, err = handler.UpsertModelProvider(authCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:         "bad-provider",
		ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for missing target, got %v", err)
	}

	// Rejects raw plaintext secret passed as secret_id.
	_, err = handler.UpsertModelProvider(authCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:         "bad-secret-id",
		ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
		BaseUrl:      "https://api.anthropic.com",
		SecretId:     "sk-ant-api03-raw-plaintext-secret",
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for raw secret in secret_id, got %v", err)
	}
}

func TestCatalogCRUDAndRestrictionsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	// The fixtures below store real `secrets` rows; hold the global secrets lock for
	// their lifetime so a concurrent vault KEK rotation cannot trip over them.
	db.LockSecretsGlobal(t, sysPool)
	ctx := context.Background()

	ownerID := uuid.New()
	memberID := uuid.New()
	wsID := uuid.New()
	deviceID := uuid.New()
	endpointID := uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $3, 'Catalog Owner', 'owner'),
				($2, $4, 'Catalog Member', 'member')`,
			ownerID, memberID,
			"cat-owner-"+ownerID.String()+"@example.invalid",
			"cat-member-"+memberID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
			VALUES ($1, 'cat-ws', $2, 'team')`,
			wsID, ownerID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $2, 'owner'),
				($1, $3, 'member')`,
			wsID, ownerID, memberID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id)
			VALUES ($1, $2, 'gpu-node', 'server_node', $3)`,
			deviceID, "fp-cat-"+deviceID.String(), ownerID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_endpoints (id, device_id, service_type, protocol, port, base_path)
			VALUES ($1, $2, 'local_llm', 'http', 11434, '/v1')`,
			endpointID, deviceID,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed catalog fixtures: %v", err)
	}

	key := make([]byte, vault.KEKSize)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kr, err := vault.NewKeyring("v1", key)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	vaultSvc, err := vault.NewService(appPool, kr)
	if err != nil {
		t.Fatalf("vault.NewService: %v", err)
	}
	catSvc, err := modelcatalog.NewService(appPool)
	if err != nil {
		t.Fatalf("modelcatalog.NewService: %v", err)
	}
	handler := vault.NewVaultServiceHandler(vaultSvc, catSvc)

	// Create a global secret (valid for model_providers) and a workspace secret (must be rejected by 00008).
	globalSecret, err := vaultSvc.EncryptAndStoreSystem(ctx, vault.CreateSecretInput{
		WorkspaceID: nil,
		Name:        "catalog-global-key-" + uuid.NewString(),
		SecretType:  "api_key",
		Plaintext:   []byte("sk-ant-api03-real-key-never-returned"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStoreSystem global: %v", err)
	}
	wsSecret, err := vaultSvc.EncryptAndStoreSystem(ctx, vault.CreateSecretInput{
		WorkspaceID: &wsID,
		Name:        "catalog-ws-key-" + uuid.NewString(),
		SecretType:  "api_key",
		Plaintext:   []byte("sk-ws-only"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStoreSystem ws: %v", err)
	}

	var createdProviderIDs []uuid.UUID
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if len(createdProviderIDs) > 0 {
				_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = ANY($1)`, createdProviderIDs)
			}
			_, _ = tx.Exec(ctx, `DELETE FROM device_endpoints WHERE id = $1`, endpointID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, deviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, globalSecret.ID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ownerID, memberID})
			return nil
		})
	})

	ownerCtx := auth.WithScope(ctx, db.Scope{UserID: &ownerID, WorkspaceID: &wsID})
	memberCtx := auth.WithScope(ctx, db.Scope{UserID: &memberID, WorkspaceID: &wsID})

	// Member cannot mutate modelcatalog.
	_, err = handler.UpsertModelProvider(memberCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:         "member-blocked-" + uuid.NewString(),
		ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE,
		BaseUrl:      "https://api.example.com",
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for member UpsertModelProvider, got %v", err)
	}

	// Workspace-scoped secret_id on global model_provider is rejected by 00008 trigger.
	_, err = handler.UpsertModelProvider(ownerCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:         "cross-ws-sec-" + uuid.NewString(),
		ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
		BaseUrl:      "https://api.anthropic.com",
		SecretId:     wsSecret.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for workspace-scoped secret on provider, got %v", err)
	}

	// Owner creates cloud provider with global secret_id and secret-bearing headers/url that get redacted.
	provName := "anthropic-prod-" + uuid.NewString()
	upResp, err := handler.UpsertModelProvider(ownerCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:             provName,
		ProviderType:     hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
		BaseUrl:          "https://user:superpass@api.anthropic.com/v1",
		SecretId:         globalSecret.ID.String(),
		ExtraHeadersJson: `{"x-api-key":"sk-ant-api03-abcdefghijklmnopqrstuv","x-custom":"ok"}`,
		IsEnabled:        true,
	}))
	if err != nil {
		t.Fatalf("UpsertModelProvider: %v", err)
	}
	prov := upResp.Msg.GetProvider()
	provID := uuid.MustParse(prov.GetId())
	createdProviderIDs = append(createdProviderIDs, provID)

	if prov.GetSecretId() != globalSecret.ID.String() {
		t.Fatalf("SecretId = %q, want %q", prov.GetSecretId(), globalSecret.ID)
	}
	if strings.Contains(prov.GetBaseUrl(), "superpass") ||
		strings.Contains(prov.GetExtraHeadersJson(), "sk-ant-api03-abcdefghijklmnopqrstuv") ||
		strings.Contains(prov.String(), "sk-ant-api03-real-key-never-returned") {
		t.Fatalf("provider leaked unredacted secret material: %+v", prov)
	}
	if !strings.Contains(prov.GetExtraHeadersJson(), "[REDACTED]") || !strings.Contains(prov.GetBaseUrl(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in sanitized fields, got url=%q headers=%q", prov.GetBaseUrl(), prov.GetExtraHeadersJson())
	}

	// Owner creates a second provider bound to device_endpoint_id (tests 00004 ON DELETE RESTRICT).
	localProvName := "local-ollama-" + uuid.NewString()
	localProvResp, err := handler.UpsertModelProvider(ownerCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:             localProvName,
		ProviderType:     hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OLLAMA,
		DeviceEndpointId: endpointID.String(),
		IsEnabled:        false,
	}))
	if err != nil {
		t.Fatalf("UpsertModelProvider local endpoint: %v", err)
	}
	localProvID := uuid.MustParse(localProvResp.Msg.GetProvider().GetId())
	createdProviderIDs = append(createdProviderIDs, localProvID)

	// Deleting referenced device_endpoint must fail with 23503 -> ErrDeviceEndpointInUse (00004).
	err = db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, delErr := tx.Exec(ctx, `DELETE FROM device_endpoints WHERE id = $1`, endpointID)
		return delErr
	})
	mappedDelErr := modelcatalog.MapPGError(err)
	if !errors.Is(mappedDelErr, modelcatalog.ErrDeviceEndpointInUse) {
		t.Fatalf("deleting referenced device_endpoint mapped to %v, want ErrDeviceEndpointInUse (raw=%v)", mappedDelErr, err)
	}
	if connect.CodeOf(modelcatalog.ToConnectError(mappedDelErr)) != connect.CodeFailedPrecondition {
		t.Fatalf("expected FailedPrecondition for ErrDeviceEndpointInUse")
	}

	// Upsert models with fixed-point pricing and list them as member.
	mResp, err := handler.UpsertModel(ownerCtx, connect.NewRequest(&hubv1.UpsertModelRequest{
		ProviderId:       provID.String(),
		ModelCode:        "claude-sonnet-4-6",
		DisplayName:      "Claude Sonnet 4.6",
		ContextWindow:    200000,
		MaxOutputTokens:  16384,
		CapabilitiesJson: `{"tools":true,"reasoning":true,"prompt_cache":true}`,
		PricingPer_1M: &hubv1.ModelPricing{
			InputUsd:      "3.000000",
			OutputUsd:     "15",
			CacheReadUsd:  "0.3",
			CacheWriteUsd: "3.75",
		},
		IsEnabled: true,
	}))
	if err != nil {
		t.Fatalf("UpsertModel: %v", err)
	}
	if mResp.Msg.GetModel().GetPricingPer_1M().GetOutputUsd() != "15.000000" ||
		mResp.Msg.GetModel().GetPricingPer_1M().GetCacheReadUsd() != "0.300000" {
		t.Fatalf("unexpected normalized pricing: %+v", mResp.Msg.GetModel().GetPricingPer_1M())
	}

	// Upsert disabled model on local provider and test enabled_only filtering.
	if _, err := handler.UpsertModel(ownerCtx, connect.NewRequest(&hubv1.UpsertModelRequest{
		ProviderId:      localProvID.String(),
		ModelCode:       "qwen2.5-coder:32b",
		DisplayName:     "Qwen2.5 Coder 32B",
		ContextWindow:   32768,
		MaxOutputTokens: 8192,
		IsEnabled:       false,
	})); err != nil {
		t.Fatalf("UpsertModel local: %v", err)
	}

	listProvEnabled, err := handler.ListModelProviders(memberCtx, connect.NewRequest(&hubv1.ListModelProvidersRequest{
		EnabledOnly: true,
	}))
	if err != nil {
		t.Fatalf("member ListModelProviders: %v", err)
	}
	foundCloud, foundLocal := false, false
	for _, p := range listProvEnabled.Msg.GetProviders() {
		if p.GetId() == provID.String() {
			foundCloud = true
		}
		if p.GetId() == localProvID.String() {
			foundLocal = true
		}
	}
	if !foundCloud || foundLocal {
		t.Fatalf("enabled_only filter mismatch: foundCloud=%v foundLocal=%v", foundCloud, foundLocal)
	}

	listModelsResp, err := handler.ListModels(memberCtx, connect.NewRequest(&hubv1.ListModelsRequest{
		ProviderId:  provID.String(),
		EnabledOnly: true,
	}))
	if err != nil {
		t.Fatalf("member ListModels: %v", err)
	}
	if len(listModelsResp.Msg.GetModels()) != 1 || listModelsResp.Msg.GetModels()[0].GetModelCode() != "claude-sonnet-4-6" {
		t.Fatalf("unexpected ListModels response: %+v", listModelsResp.Msg.GetModels())
	}

	// Delete local provider, then deleting device_endpoint succeeds.
	deleted, err := catSvc.DeleteProvider(ctx, localProvID)
	if err != nil || !deleted {
		t.Fatalf("DeleteProvider: deleted=%v err=%v", deleted, err)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM device_endpoints WHERE id = $1`, endpointID)
		return err
	}); err != nil {
		t.Fatalf("expected device_endpoint delete to succeed after provider removal: %v", err)
	}
}

func TestCatalogBedrockRejectedAndUpsertsIdempotentIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()

	ownerID := uuid.New()
	wsID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Catalog Idem Owner', 'owner')`,
			ownerID, "cat-idem-"+ownerID.String()+"@example.invalid"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
			VALUES ($1, 'cat-idem-ws', $2, 'team')`, wsID, ownerID)
		return err
	}); err != nil {
		t.Fatalf("seed catalog idempotency fixtures: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE provider_id IN (SELECT id FROM model_providers WHERE name LIKE 'cat-idem-%')`)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE name LIKE 'cat-idem-%'`)
			_, _ = tx.Exec(ctx, `DELETE FROM global_idempotency_keys WHERE idempotency_key LIKE 'cat-idem-%'`)
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, ownerID)
			return nil
		})
	})

	svc, err := modelcatalog.NewService(appPool)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ownerCtx := auth.WithScope(ctx, db.Scope{UserID: &ownerID, WorkspaceID: &wsID})
	noWSCtx := auth.WithScope(ctx, db.Scope{UserID: &ownerID})

	// Bedrock has no adapter; it must fail at write time with an actionable error.
	_, err = svc.UpsertModelProvider(ownerCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:         "cat-idem-bedrock",
		ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_BEDROCK,
		BaseUrl:      "https://bedrock-runtime.us-east-1.amazonaws.com",
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "bedrock is not implemented") {
		t.Fatalf("bedrock upsert error = %v, want InvalidArgument mentioning bedrock", err)
	}

	// A global catalog write honors idempotency_key even when no workspace is supplied.
	noWSReq := &hubv1.UpsertModelProviderRequest{
		Name:           "cat-idem-no-ws",
		ProviderType:   hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
		BaseUrl:        "https://api.anthropic.com",
		IsEnabled:      true,
		IdempotencyKey: "cat-idem-no-ws",
	}
	noWSFirst, err := svc.UpsertModelProvider(noWSCtx, connect.NewRequest(noWSReq))
	if err != nil {
		t.Fatalf("first global UpsertModelProvider without workspace: %v", err)
	}
	noWSSecond, err := svc.UpsertModelProvider(noWSCtx, connect.NewRequest(noWSReq))
	if err != nil {
		t.Fatalf("replayed global UpsertModelProvider without workspace: %v", err)
	}
	if noWSFirst.Msg.GetProvider().GetId() == "" || noWSFirst.Msg.GetProvider().GetId() != noWSSecond.Msg.GetProvider().GetId() {
		t.Fatalf("global idempotent provider ids = %q / %q", noWSFirst.Msg.GetProvider().GetId(), noWSSecond.Msg.GetProvider().GetId())
	}

	provReq := &hubv1.UpsertModelProviderRequest{
		Name:           "cat-idem-provider",
		ProviderType:   hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
		BaseUrl:        "https://api.anthropic.com",
		IsEnabled:      true,
		IdempotencyKey: "cat-idem-provider-key",
	}
	first, err := svc.UpsertModelProvider(ownerCtx, connect.NewRequest(provReq))
	if err != nil {
		t.Fatalf("first UpsertModelProvider: %v", err)
	}
	second, err := svc.UpsertModelProvider(ownerCtx, connect.NewRequest(provReq))
	if err != nil {
		t.Fatalf("replayed UpsertModelProvider: %v", err)
	}
	if first.Msg.GetProvider().GetId() == "" || first.Msg.GetProvider().GetId() != second.Msg.GetProvider().GetId() {
		t.Fatalf("idempotent provider ids = %q / %q", first.Msg.GetProvider().GetId(), second.Msg.GetProvider().GetId())
	}

	var provCount int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM model_providers WHERE name = 'cat-idem-provider'`).Scan(&provCount)
	}); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if provCount != 1 {
		t.Fatalf("provider rows = %d, want 1 after replay", provCount)
	}

	// Reusing the key with a different payload is a conflict, not a second write.
	conflictReq := &hubv1.UpsertModelProviderRequest{
		Name:           "cat-idem-provider-conflict",
		ProviderType:   hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
		BaseUrl:        "https://api.anthropic.com",
		IsEnabled:      true,
		IdempotencyKey: "cat-idem-provider-key",
	}
	if _, err := svc.UpsertModelProvider(ownerCtx, connect.NewRequest(conflictReq)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("conflicting provider replay error = %v, want AlreadyExists", err)
	}

	modelReq := &hubv1.UpsertModelRequest{
		ProviderId:      first.Msg.GetProvider().GetId(),
		ModelCode:       "cat-idem-model",
		DisplayName:     "Catalog Idem Model",
		ContextWindow:   8192,
		MaxOutputTokens: 2048,
		IdempotencyKey:  "cat-idem-model-key",
		IsEnabled:       true,
	}
	modelFirst, err := svc.UpsertModel(ownerCtx, connect.NewRequest(modelReq))
	if err != nil {
		t.Fatalf("first UpsertModel: %v", err)
	}
	modelSecond, err := svc.UpsertModel(ownerCtx, connect.NewRequest(modelReq))
	if err != nil {
		t.Fatalf("replayed UpsertModel: %v", err)
	}
	if modelFirst.Msg.GetModel().GetId() == "" || modelFirst.Msg.GetModel().GetId() != modelSecond.Msg.GetModel().GetId() {
		t.Fatalf("idempotent model ids = %q / %q", modelFirst.Msg.GetModel().GetId(), modelSecond.Msg.GetModel().GetId())
	}
}
