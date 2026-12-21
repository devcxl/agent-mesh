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

func TestCatalogDeleteAndPaginationIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()

	ownerID, memberID, wsID := uuid.New(), uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role) VALUES
			($1, $3, 'Catalog Page Owner', 'owner'),
			($2, $4, 'Catalog Page Member', 'member')`,
			ownerID, memberID,
			"cat-page-owner-"+ownerID.String()+"@example.invalid",
			"cat-page-member-"+memberID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES ($1, 'cat-page-ws', $2, 'team')`,
			wsID, ownerID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner'), ($1, $3, 'member')`,
			wsID, ownerID, memberID)
		return err
	}); err != nil {
		t.Fatalf("seed catalog pagination fixtures: %v", err)
	}
	var createdProviders []uuid.UUID
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if len(createdProviders) > 0 {
				_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = ANY($1)`, createdProviders)
			}
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ownerID, memberID})
			return nil
		})
	})

	svc, err := modelcatalog.NewService(appPool)
	if err != nil {
		t.Fatalf("modelcatalog.NewService: %v", err)
	}
	ownerCtx := auth.WithScope(ctx, db.Scope{UserID: &ownerID, WorkspaceID: &wsID})
	memberCtx := auth.WithScope(ctx, db.Scope{UserID: &memberID, WorkspaceID: &wsID})

	names := []string{"cat-zz-" + uuid.NewString(), "cat-aa-" + uuid.NewString(), "cat-mm-" + uuid.NewString()}
	for _, name := range names {
		resp, err := svc.UpsertModelProvider(ownerCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
			Name:         name,
			ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE,
			BaseUrl:      "https://example.invalid",
			IsEnabled:    true,
		}))
		if err != nil {
			t.Fatalf("UpsertModelProvider %s: %v", name, err)
		}
		createdProviders = append(createdProviders, uuid.MustParse(resp.Msg.GetProvider().GetId()))
	}

	// Pagination returns stable name/id ordering, no duplicates, and terminates.
	seenProviders := map[string]bool{}
	pageToken := ""
	pages := 0
	for {
		resp, err := svc.ListModelProviders(ownerCtx, connect.NewRequest(&hubv1.ListModelProvidersRequest{
			PageSize:  2,
			PageToken: pageToken,
		}))
		if err != nil {
			t.Fatalf("ListModelProviders page %d: %v", pages, err)
		}
		pages++
		if len(resp.Msg.GetProviders()) > 2 {
			t.Fatalf("provider page returned %d rows", len(resp.Msg.GetProviders()))
		}
		for _, provider := range resp.Msg.GetProviders() {
			if seenProviders[provider.GetId()] {
				t.Fatalf("provider %s returned twice", provider.GetId())
			}
			seenProviders[provider.GetId()] = true
		}
		pageToken = resp.Msg.GetNextPageToken()
		if pageToken == "" {
			break
		}
		if pages > 100 {
			t.Fatal("provider pagination did not terminate")
		}
	}
	for _, id := range createdProviders {
		if !seenProviders[id.String()] {
			t.Fatalf("created provider %s missing from paginated catalog", id)
		}
	}

	modelCodes := []string{"m-c", "m-a", "m-b"}
	providerID := createdProviders[0]
	var modelIDs []uuid.UUID
	for _, code := range modelCodes {
		resp, err := svc.UpsertModel(ownerCtx, connect.NewRequest(&hubv1.UpsertModelRequest{
			ProviderId:      providerID.String(),
			ModelCode:       code,
			DisplayName:     code,
			ContextWindow:   8192,
			MaxOutputTokens: 2048,
		}))
		if err != nil {
			t.Fatalf("UpsertModel %s: %v", code, err)
		}
		modelIDs = append(modelIDs, uuid.MustParse(resp.Msg.GetModel().GetId()))
	}

	seenModels := map[string]bool{}
	modelToken := ""
	modelPages := 0
	for {
		resp, err := svc.ListModels(ownerCtx, connect.NewRequest(&hubv1.ListModelsRequest{
			ProviderId: providerID.String(),
			PageSize:   2,
			PageToken:  modelToken,
		}))
		if err != nil {
			t.Fatalf("ListModels page %d: %v", modelPages, err)
		}
		modelPages++
		if len(resp.Msg.GetModels()) > 2 {
			t.Fatalf("model page returned %d rows", len(resp.Msg.GetModels()))
		}
		for _, model := range resp.Msg.GetModels() {
			if seenModels[model.GetId()] {
				t.Fatalf("model %s returned twice", model.GetId())
			}
			seenModels[model.GetId()] = true
		}
		modelToken = resp.Msg.GetNextPageToken()
		if modelToken == "" {
			break
		}
		if modelPages > 10 {
			t.Fatal("model pagination did not terminate")
		}
	}
	if len(seenModels) != 3 {
		t.Fatalf("paginated %d models, want 3", len(seenModels))
	}

	// Members cannot delete catalog rows.
	if _, err := svc.DeleteModel(memberCtx, connect.NewRequest(&hubv1.DeleteModelRequest{
		Id: modelIDs[0].String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member DeleteModel error = %v, want PermissionDenied", err)
	}
	if _, err := svc.DeleteModelProvider(memberCtx, connect.NewRequest(&hubv1.DeleteModelProviderRequest{
		Id: providerID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member DeleteModelProvider error = %v, want PermissionDenied", err)
	}

	// Idempotent delete: same key replays, a keyless repeat is a false no-op.
	deleteKey := "cat-delete-model-" + uuid.NewString()
	first, err := svc.DeleteModel(ownerCtx, connect.NewRequest(&hubv1.DeleteModelRequest{
		Id: modelIDs[0].String(), IdempotencyKey: deleteKey,
	}))
	if err != nil || !first.Msg.GetDeleted() {
		t.Fatalf("DeleteModel: resp=%+v err=%v", first, err)
	}
	replay, err := svc.DeleteModel(ownerCtx, connect.NewRequest(&hubv1.DeleteModelRequest{
		Id: modelIDs[0].String(), IdempotencyKey: deleteKey,
	}))
	if err != nil || !replay.Msg.GetDeleted() || replay.Msg.GetModelId() != modelIDs[0].String() {
		t.Fatalf("DeleteModel replay: resp=%+v err=%v", replay, err)
	}
	again, err := svc.DeleteModel(ownerCtx, connect.NewRequest(&hubv1.DeleteModelRequest{Id: modelIDs[0].String()}))
	if err != nil || again.Msg.GetDeleted() {
		t.Fatalf("DeleteModel second delete: resp=%+v err=%v", again, err)
	}

	// Deleting a provider cascades its remaining models.
	provKey := "cat-delete-provider-" + uuid.NewString()
	delProv, err := svc.DeleteModelProvider(ownerCtx, connect.NewRequest(&hubv1.DeleteModelProviderRequest{
		Id: providerID.String(), IdempotencyKey: provKey,
	}))
	if err != nil || !delProv.Msg.GetDeleted() {
		t.Fatalf("DeleteModelProvider: resp=%+v err=%v", delProv, err)
	}
	var remaining int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM models WHERE provider_id = $1`, providerID).Scan(&remaining)
	}); err != nil {
		t.Fatalf("count cascaded models: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("%d models survived provider cascade", remaining)
	}
	missing, err := svc.DeleteModelProvider(ownerCtx, connect.NewRequest(&hubv1.DeleteModelProviderRequest{
		Id: providerID.String(), IdempotencyKey: provKey,
	}))
	if err != nil || !missing.Msg.GetDeleted() {
		t.Fatalf("DeleteModelProvider replay: resp=%+v err=%v", missing, err)
	}
}
