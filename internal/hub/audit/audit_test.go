package audit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRedactedPayloadBoundsAndRedacts(t *testing.T) {
	payload, err := redactedPayload(map[string]any{
		"api_key": "sk-audit-unit-secret-000000000001",
		"name":    "visible",
		"nested":  map[string]any{"token": "ghp_auditunittoken000000000001"},
	})
	if err != nil {
		t.Fatalf("redactedPayload: %v", err)
	}
	if payload == nil {
		t.Fatal("expected a payload")
	}
	if strings.Contains(*payload, "sk-audit-unit-secret") || strings.Contains(*payload, "ghp_auditunit") {
		t.Fatalf("payload leaked a secret: %s", *payload)
	}
	if !json.Valid([]byte(*payload)) {
		t.Fatalf("payload is not valid JSON: %s", *payload)
	}
	if !strings.Contains(*payload, "visible") {
		t.Fatalf("payload dropped a safe field: %s", *payload)
	}

	large, err := redactedPayload(map[string]any{"blob": strings.Repeat("x", maxPayloadBytes*2)})
	if err != nil {
		t.Fatalf("redactedPayload large: %v", err)
	}
	if large == nil || *large != `{"truncated":true}` {
		t.Fatalf("oversized payload = %v, want truncation marker", large)
	}
}

func TestActorContextRoundTrip(t *testing.T) {
	userID := uuid.New()
	ctx := WithActor(context.Background(), UserActor(userID))
	actor, ok := ActorFromContext(ctx)
	if !ok {
		t.Fatal("expected actor in context")
	}
	if actor.Type != ActorUser || actor.UserID == nil || *actor.UserID != userID {
		t.Fatalf("actor = %+v, want user %s", actor, userID)
	}

	if _, ok := ActorFromContext(context.Background()); ok {
		t.Fatal("unexpected actor in empty context")
	}
}

func TestBoundString(t *testing.T) {
	if got := boundString("   ", 10); got != nil {
		t.Fatalf("blank value = %v, want nil", *got)
	}
	got := boundString("  abcdef  ", 4)
	if got == nil || *got != "abcd" {
		t.Fatalf("bounded value = %v, want abcd", got)
	}
}
