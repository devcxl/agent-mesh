package modelcatalog_test

import (
	"context"
	"strings"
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

// TestCatalogMutationsWriteAuditHistory proves provider/model upserts and
// deletes persist durable catalog audit rows attributed to the calling admin,
// without endpoint/header/secret material.
func TestCatalogMutationsWriteAuditHistory(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	adminID, wsID := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status)
			VALUES ($1, $2, 'Catalog Audit Admin', 'owner', 'active')`,
			adminID, "catalog-audit-"+adminID.String()[:8]+"@example.invalid"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
			VALUES ($1, $2, $3, 'team')`, wsID, "catalog-audit-"+wsID.String()[:8], adminID)
		return err
	}); err != nil {
		t.Fatalf("seed catalog audit fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, adminID)
			return nil
		})
	})

	svc, err := modelcatalog.NewService(appPool)
	if err != nil {
		t.Fatalf("modelcatalog.NewService: %v", err)
	}
	adminCtx := auth.WithScope(ctx, db.Scope{UserID: &adminID, WorkspaceID: &wsID})
	secretURL := "https://catalog-audit.invalid/sk-catalogaudit00000000000001"

	provName := "audit-provider-" + uuid.NewString()[:8]
	provResp, err := svc.UpsertModelProvider(adminCtx, connect.NewRequest(&hubv1.UpsertModelProviderRequest{
		Name:         provName,
		ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE,
		BaseUrl:      secretURL,
		IsEnabled:    true,
	}))
	if err != nil {
		t.Fatalf("UpsertModelProvider: %v", err)
	}
	providerID := provResp.Msg.GetProvider().GetId()

	modelCode := "audit-model-" + uuid.NewString()[:8]
	modelResp, err := svc.UpsertModel(adminCtx, connect.NewRequest(&hubv1.UpsertModelRequest{
		ProviderId:      providerID,
		ModelCode:       modelCode,
		DisplayName:     "Audit Model",
		ContextWindow:   4096,
		MaxOutputTokens: 1024,
		IsEnabled:       true,
	}))
	if err != nil {
		t.Fatalf("UpsertModel: %v", err)
	}
	modelID := modelResp.Msg.GetModel().GetId()

	if _, err := svc.DeleteModel(adminCtx, connect.NewRequest(&hubv1.DeleteModelRequest{Id: modelID})); err != nil {
		t.Fatalf("DeleteModel: %v", err)
	}
	if _, err := svc.DeleteModelProvider(adminCtx, connect.NewRequest(&hubv1.DeleteModelProviderRequest{Id: providerID})); err != nil {
		t.Fatalf("DeleteModelProvider: %v", err)
	}

	rows, err := sysPool.Query(ctx, `
		SELECT event_type, actor_type, actor_user_id, resource_type, COALESCE(resource_id::text, ''),
		       summary, COALESCE(payload::text, '')
		FROM audit_events
		WHERE source = 'catalog'
		  AND resource_id = ANY($1::uuid[])
		ORDER BY occurred_at ASC`,
		[]uuid.UUID{uuid.MustParse(providerID), uuid.MustParse(modelID)})
	if err != nil {
		t.Fatalf("query catalog audit rows: %v", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	var allText strings.Builder
	for rows.Next() {
		var eventType, actorType, resourceType, resourceID, summary, payload string
		var actorUserID uuid.UUID
		if err := rows.Scan(&eventType, &actorType, &actorUserID, &resourceType, &resourceID, &summary, &payload); err != nil {
			t.Fatalf("scan catalog audit row: %v", err)
		}
		if actorType != "user" || actorUserID != adminID {
			t.Fatalf("catalog audit actor = %s/%s, want user/%s", actorType, actorUserID, adminID)
		}
		if eventType != "modelcatalog.provider_upserted" && eventType != "modelcatalog.provider_deleted" &&
			eventType != "modelcatalog.model_upserted" && eventType != "modelcatalog.model_deleted" {
			t.Fatalf("unexpected catalog event type %q", eventType)
		}
		seen[eventType] = true
		allText.WriteString(summary)
		allText.WriteString(payload)
		allText.WriteString(resourceType)
		allText.WriteString(resourceID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("catalog audit rows: %v", err)
	}
	for _, want := range []string{
		"modelcatalog.provider_upserted", "modelcatalog.provider_deleted",
		"modelcatalog.model_upserted", "modelcatalog.model_deleted",
	} {
		if !seen[want] {
			t.Fatalf("missing catalog audit event %q (got %v)", want, seen)
		}
	}
	if strings.Contains(allText.String(), secretURL) || strings.Contains(allText.String(), "sk-catalogaudit") {
		t.Fatalf("catalog audit rows leaked provider endpoint/secret: %s", allText.String())
	}
}
