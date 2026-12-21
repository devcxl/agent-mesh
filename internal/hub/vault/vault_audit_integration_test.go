package vault_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

// TestSecretMutationsWriteRedactedAudit proves workspace secret create/delete
// persist durable audit rows attributed to the user, and that no plaintext or
// ciphertext ever reaches the audit table.
func TestSecretMutationsWriteRedactedAudit(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	db.LockSecretsGlobal(t, sysPool)
	f := seedVaultFixtures(t, sysPool)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	kr, err := vault.NewKeyring("v1", randomKey(t))
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	svc, err := vault.NewService(appPool, kr)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ownerCtx := auth.WithScope(ctx, db.Scope{UserID: &f.ownerID, WorkspaceID: &f.wsAID})

	plaintext := "sk-secretAuditPlaintext000000000001"
	name := "audit-secret-" + uuid.NewString()[:8]
	created, err := svc.CreateSecret(ownerCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    f.wsAID.String(),
		Name:           name,
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: plaintext,
	}))
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	secretID := created.Msg.GetSecret().GetId()

	if _, err := svc.DeleteSecret(ownerCtx, connect.NewRequest(&hubv1.DeleteSecretRequest{
		SecretId:    secretID,
		WorkspaceId: f.wsAID.String(),
	})); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}

	rows, err := sysPool.Query(ctx, `
		SELECT event_type, actor_type, actor_user_id, resource_type, COALESCE(resource_id::text, ''),
		       summary, COALESCE(payload::text, '')
		FROM audit_events
		WHERE source = 'secret' AND resource_id = $1
		ORDER BY occurred_at ASC`, uuid.MustParse(secretID))
	if err != nil {
		t.Fatalf("query secret audit rows: %v", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	var allText strings.Builder
	for rows.Next() {
		var eventType, actorType, resourceType, resourceID, summary, payload string
		var actorUserID uuid.UUID
		if err := rows.Scan(&eventType, &actorType, &actorUserID, &resourceType, &resourceID, &summary, &payload); err != nil {
			t.Fatalf("scan secret audit row: %v", err)
		}
		if actorType != "user" || actorUserID != f.ownerID {
			t.Fatalf("secret audit actor = %s/%s, want user/%s", actorType, actorUserID, f.ownerID)
		}
		if eventType != "secret.created" && eventType != "secret.deleted" {
			t.Fatalf("unexpected secret event type %q", eventType)
		}
		seen[eventType] = true
		allText.WriteString(resourceType)
		allText.WriteString(resourceID)
		allText.WriteString(summary)
		allText.WriteString(payload)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("secret audit rows: %v", err)
	}
	if !seen["secret.created"] || !seen["secret.deleted"] {
		t.Fatalf("missing secret audit events (got %v)", seen)
	}
	if strings.Contains(allText.String(), plaintext) || strings.Contains(allText.String(), "encrypted") {
		t.Fatalf("secret audit rows leaked plaintext/ciphertext: %s", allText.String())
	}
	if !strings.Contains(allText.String(), name) {
		t.Fatalf("secret audit rows missing the secret name: %s", allText.String())
	}
}
