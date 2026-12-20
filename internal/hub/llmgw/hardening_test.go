package llmgw_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/llmgw"
)

func TestCircuitBreakerReleaseProbe(t *testing.T) {
	now := time.Unix(2000, 0)
	cb := llmgw.NewCircuitBreakerRegistry(llmgw.CircuitConfig{
		FailureThreshold: 1,
		OpenTimeout:      10 * time.Second,
		Now:              func() time.Time { return now },
	})
	pid := uuid.New()
	cb.RecordFailure(pid)
	if cb.State(pid) != llmgw.CircuitOpen {
		t.Fatalf("state = %s, want open", cb.State(pid))
	}
	now = now.Add(11 * time.Second)
	if !cb.Allow(pid) {
		t.Fatal("expected half-open probe to be admitted")
	}
	if cb.Allow(pid) {
		t.Fatal("expected concurrent probe rejection")
	}
	cb.ReleaseProbe(pid)
	if !cb.Allow(pid) {
		t.Fatal("expected probe slot to be reusable after ReleaseProbe")
	}
}

func TestSelectCandidateChainFiltersPrimaryCapabilities(t *testing.T) {
	primaryID := uuid.New()
	fallbackID := uuid.New()
	primary := &llmgw.ModelCandidate{
		ModelID:          primaryID,
		ProviderID:       uuid.New(),
		ModelCode:        "primary-no-tools",
		CapabilitiesJSON: []byte(`{"tools":false}`),
	}
	fallback := llmgw.ModelCandidate{
		ModelID:          fallbackID,
		ProviderID:       uuid.New(),
		ModelCode:        "fallback-with-tools",
		CapabilitiesJSON: []byte(`{"tools":true}`),
	}
	chain := llmgw.SelectCandidateChain(primary, []llmgw.ModelCandidate{*primary, fallback}, llmgw.RequiredCapabilities{Tools: true})
	if len(chain) != 1 || chain[0].ModelID != fallbackID {
		t.Fatalf("chain = %+v, want only capable fallback", chain)
	}
}

func TestIdempotencyKeyDerivesStableMessageID(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	sessID := uuid.New()
	var captured []uuid.UUID
	store := &memoryStore{
		preflightFn: func(_ context.Context, scope db.Scope, p llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
			captured = append(captured, p.MessageID)
			return &llmgw.PreflightResult{
				SessionID:      p.SessionID,
				WorkspaceID:    wsID,
				MessageID:      p.MessageID,
				EffectiveScope: scope,
			}, nil
		},
	}
	svc, err := llmgw.NewService(nil, &stubSecretDecryptor{}, llmgw.WithStore(store))
	if err != nil {
		t.Fatalf("NewService with store: %v", err)
	}
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	req := &hubv1.StreamChatRequest{
		SessionId:      sessID.String(),
		IdempotencyKey: "retry-key-1",
	}
	for i := 0; i < 2; i++ {
		err = svc.ExecuteTurn(context.Background(), scope, req, nil)
		if !errors.Is(err, llmgw.ErrModelUnavailable) {
			t.Fatalf("ExecuteTurn #%d err = %v, want ErrModelUnavailable", i, err)
		}
	}
	if len(captured) != 2 || captured[0] != captured[1] {
		t.Fatalf("derived message ids = %v, want identical", captured)
	}
}
