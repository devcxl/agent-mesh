package memory

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/catalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type captureExtractionLLM struct {
	req       LLMRequest
	response  LLMResponse
	err       error
	callCount int
}

func (c *captureExtractionLLM) ExtractCandidates(_ context.Context, req LLMRequest) (LLMResponse, error) {
	c.req = req
	c.callCount++
	return c.response, c.err
}

type fakeChatProvider struct {
	events []chat.StreamEvent
	err    error
	req    chat.ChatRequest
}

func (f *fakeChatProvider) StreamChat(_ context.Context, req chat.ChatRequest) (<-chan chat.StreamEvent, error) {
	f.req = req
	if f.err != nil {
		return nil, f.err
	}
	ch := make(chan chat.StreamEvent, len(f.events))
	for _, event := range f.events {
		ch <- event
	}
	close(ch)
	return ch, nil
}

func TestLLMExtractorRedactsAndClampsCandidates(t *testing.T) {
	adapter := &captureExtractionLLM{response: LLMResponse{
		Candidates: []Candidate{
			{
				MemoryType: "fact",
				Content:    "deploy key sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456",
				Importance: 99,
				Confidence: -3,
				TrustLevel: TrustVerified,
				Metadata:   []byte(`{"note":"ghp_abcdefghijklmnopqrst"}`),
			},
			{MemoryType: "fact", Content: "   "},
			{MemoryType: "not-a-type", Content: "still normalized"},
		},
		TokenUsage: []byte(`{"input_tokens":3}`),
		CostUSD:    "0.000003",
	}}
	modelID := uuid.New()
	extractor := &LLMExtractor{LLM: adapter, ModelID: &modelID, MaxCandidates: 5}

	result, err := extractor.Extract(context.Background(), ExtractionInput{
		WorkspaceID: uuid.New(),
		Blocks: []MessageBlock{
			{Role: "user", SeqIndex: 0, BlockType: "text", Content: "token ghp_abcdefghijklmnopqrst and remember this"},
		},
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if strings.Contains(adapter.req.Input, "ghp_abcdefghijklmnopqrst") {
		t.Fatalf("adapter observed unredacted input: %q", adapter.req.Input)
	}
	if adapter.req.SystemPrompt == "" {
		t.Fatal("expected default extraction system prompt")
	}
	if len(result.Candidates) != 2 {
		t.Fatalf("expected 2 valid candidates, got %d", len(result.Candidates))
	}
	first := result.Candidates[0]
	if strings.Contains(first.Content, "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456") {
		t.Fatalf("candidate content leaked a secret: %q", first.Content)
	}
	if first.TrustLevel != TrustAgentInferred {
		t.Fatalf("model verified claim must be clamped, got %s", first.TrustLevel)
	}
	if first.Importance != 5 || first.Confidence != 0.5 {
		t.Fatalf("invalid score defaults not applied: importance=%d confidence=%f", first.Importance, first.Confidence)
	}
	if strings.Contains(string(first.Metadata), "ghp_abcdefghijklmnopqrst") {
		t.Fatalf("metadata leaked a secret: %s", first.Metadata)
	}
	if !strings.Contains(string(first.Metadata), `"extractor":"llm"`) {
		t.Fatalf("expected llm extractor metadata, got %s", first.Metadata)
	}
	if result.ModelID == nil || *result.ModelID != modelID {
		t.Fatalf("expected model id propagation, got %v", result.ModelID)
	}
	if result.CostUSD != "0.000003" {
		t.Fatalf("cost not propagated: %s", result.CostUSD)
	}
}

func TestLLMExtractorFallbackRedactsLoggedReason(t *testing.T) {
	secret := "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	primary := &LLMExtractor{LLM: &captureExtractionLLM{err: errors.New("upstream rejected Bearer " + secret)}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	extractor := FallbackExtractor{
		Primary:  primary,
		Fallback: DeterministicExtractor{},
		Logger:   logger,
		Label:    "llm",
	}

	result, err := extractor.Extract(context.Background(), ExtractionInput{
		Blocks: []MessageBlock{{Role: "user", BlockType: "text", Content: "remember: deploy on fridays"}},
	})
	if err != nil {
		t.Fatalf("fallback Extract: %v", err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].Content != "deploy on fridays" {
		t.Fatalf("deterministic fallback did not run: %+v", result.Candidates)
	}
	if !strings.Contains(logs.String(), "falling back to deterministic") {
		t.Fatalf("expected fallback log, got %s", logs.String())
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatalf("fallback log leaked the secret: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "[REDACTED]") {
		t.Fatalf("expected redaction marker in fallback log: %s", logs.String())
	}
}

func TestFallbackExtractorReturnsErrorWhenBothFail(t *testing.T) {
	extractor := FallbackExtractor{
		Primary: ExtractorFunc(func(context.Context, ExtractionInput) (ExtractionResult, error) {
			return ExtractionResult{}, errors.New("boom")
		}),
		Fallback: ExtractorFunc(func(context.Context, ExtractionInput) (ExtractionResult, error) {
			return ExtractionResult{}, errors.New("fallback boom")
		}),
	}
	if _, err := extractor.Extract(context.Background(), ExtractionInput{}); err == nil {
		t.Fatal("expected combined failure")
	}
}

func TestChatExtractionLLMParsesJSONAndComputesCost(t *testing.T) {
	payload := `{"memories":[{` +
		`"memory_type":"preference","content":"prefers tabs","importance":7,"confidence":0.9,"trust_level":"agent_inferred"}]}`
	provider := &fakeChatProvider{events: []chat.StreamEvent{
		{Type: chat.EventTextDelta, Text: payload},
		{Type: chat.EventUsage, Usage: &chat.TokenUsage{InputTokens: 1_000_000, OutputTokens: 2_000_000}},
		{Type: chat.EventCompleted},
	}}
	llm := &ChatExtractionLLM{
		Provider:        provider,
		ModelCode:       "test-model",
		MaxOutputTokens: 512,
		Timeout:         time.Second,
		Pricing: ModelPricing{
			InputPer1MUSD:  protocol.USDAmount(1_000_000),
			OutputPer1MUSD: protocol.USDAmount(2_000_000),
		},
	}
	resp, err := llm.ExtractCandidates(context.Background(), LLMRequest{
		SystemPrompt: "system",
		Input:        "input",
		ModelID:      uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("ExtractCandidates: %v", err)
	}
	if len(resp.Candidates) != 1 || resp.Candidates[0].Content != "prefers tabs" {
		t.Fatalf("unexpected candidates: %+v", resp.Candidates)
	}
	if resp.CostUSD != "5.000000" {
		t.Fatalf("unexpected cost: %s", resp.CostUSD)
	}
	if provider.req.MaxOutputTokens != 512 || provider.req.Temperature == nil || *provider.req.Temperature != 0 {
		t.Fatalf("unexpected bounded request: %+v", provider.req)
	}
}

func TestChatExtractionLLMRejectsInvalidJSON(t *testing.T) {
	cases := map[string]string{
		"truncated":       `{"memories":[`,
		"trailing object": `{"memories":[]}{"extra":1}`,
		"missing array":   `{}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			provider := &fakeChatProvider{events: []chat.StreamEvent{{Type: chat.EventTextDelta, Text: payload}}}
			llm := &ChatExtractionLLM{Provider: provider, ModelCode: "test-model"}
			if _, err := llm.ExtractCandidates(context.Background(), LLMRequest{Input: "input"}); err == nil {
				t.Fatal("expected invalid JSON error")
			}
		})
	}
}

func TestChatExtractionLLMRejectsUnknownFields(t *testing.T) {
	provider := &fakeChatProvider{events: []chat.StreamEvent{{
		Type: chat.EventTextDelta,
		Text: `{"memories":[{"memory_type":"fact","content":"x","surprise":true}]}`,
	}}}
	llm := &ChatExtractionLLM{Provider: provider, ModelCode: "test-model"}
	if _, err := llm.ExtractCandidates(context.Background(), LLMRequest{Input: "input"}); err == nil {
		t.Fatal("expected unknown-field schema rejection")
	}
}

type fakeCatalog struct {
	models    []catalog.ModelRecord
	providers []catalog.ModelProviderRecord
}

func (f *fakeCatalog) GetModel(_ context.Context, id uuid.UUID) (*catalog.ModelRecord, error) {
	for i := range f.models {
		if f.models[i].ID == id {
			return &f.models[i], nil
		}
	}
	return nil, catalog.ErrModelNotFound
}

func (f *fakeCatalog) ListModelRecords(_ context.Context, providerID *uuid.UUID, enabledOnly bool) ([]catalog.ModelRecord, error) {
	out := make([]catalog.ModelRecord, 0, len(f.models))
	for _, model := range f.models {
		if providerID != nil && model.ProviderID != *providerID {
			continue
		}
		if enabledOnly && !model.IsEnabled {
			continue
		}
		out = append(out, model)
	}
	return out, nil
}

func (f *fakeCatalog) GetProvider(_ context.Context, id uuid.UUID) (*catalog.ModelProviderRecord, error) {
	for i := range f.providers {
		if f.providers[i].ID == id {
			return &f.providers[i], nil
		}
	}
	return nil, catalog.ErrProviderNotFound
}

func (f *fakeCatalog) ListProviders(_ context.Context, enabledOnly bool) ([]catalog.ModelProviderRecord, error) {
	out := make([]catalog.ModelProviderRecord, 0, len(f.providers))
	for _, provider := range f.providers {
		if enabledOnly && !provider.IsEnabled {
			continue
		}
		out = append(out, provider)
	}
	return out, nil
}

type fakeSecretDecryptor struct {
	plaintext []byte
	err       error
	seen      uuid.UUID
}

func (f *fakeSecretDecryptor) DecryptSecretSystem(_ context.Context, id uuid.UUID) (*vault.DecryptedSecret, error) {
	f.seen = id
	if f.err != nil {
		return nil, f.err
	}
	return &vault.DecryptedSecret{
		Metadata:  vault.SecretMetadata{ID: id, Name: "provider-key", SecretType: "api_key"},
		Plaintext: f.plaintext,
	}, nil
}

func TestResolveExtractionModelByCodeAndProvider(t *testing.T) {
	secretID := uuid.New()
	modelID, providerID := uuid.New(), uuid.New()
	cat := &fakeCatalog{
		providers: []catalog.ModelProviderRecord{{
			ID:               providerID,
			Name:             "opencode",
			ProviderType:     "openai_compatible",
			BaseURL:          stringPtrForTest("https://opencode.ai/inference/openai"),
			SecretID:         &secretID,
			ExtraHeadersJSON: []byte(`{"X-Tenant":"acme","ignored":7}`),
			IsEnabled:        true,
		}},
		models: []catalog.ModelRecord{{
			ID:              modelID,
			ProviderID:      providerID,
			ModelCode:       "deepseek-v4.1-flash",
			DisplayName:     "DeepSeek",
			ContextWindow:   128000,
			MaxOutputTokens: 2048,
			IsEnabled:       true,
			Pricing: catalog.ModelPricingMicros{
				InputUSD:  protocol.USDAmount(500_000),
				OutputUSD: protocol.USDAmount(1_000_000),
			},
		}},
	}
	secrets := &fakeSecretDecryptor{plaintext: []byte("sk-test-key")}

	binding, err := ResolveExtractionModel(context.Background(), cat, secrets, ModelSelector{
		ModelCode: "deepseek-v4.1-flash",
		Provider:  "OPENCODE",
	})
	if err != nil {
		t.Fatalf("ResolveExtractionModel: %v", err)
	}
	if binding.ModelID != modelID || binding.ProviderID != providerID {
		t.Fatalf("unexpected binding: %+v", binding)
	}
	if binding.BaseURL != "https://opencode.ai/inference/openai" || binding.APIKey != "sk-test-key" {
		t.Fatalf("unexpected endpoint/credential: %+v", binding)
	}
	if binding.ExtraHeaders["X-Tenant"] != "acme" || len(binding.ExtraHeaders) != 1 {
		t.Fatalf("unexpected headers: %+v", binding.ExtraHeaders)
	}
	if binding.Pricing.InputPer1MUSD != protocol.USDAmount(500_000) {
		t.Fatalf("pricing not mapped: %+v", binding.Pricing)
	}
	if secrets.seen != secretID {
		t.Fatalf("secret not resolved: %s", secrets.seen)
	}
	if strings.Contains(binding.String(), "sk-test-key") {
		t.Fatalf("binding String leaked the key: %s", binding.String())
	}
}

func TestResolveExtractionModelErrors(t *testing.T) {
	providerID := uuid.New()
	enabledProvider := catalog.ModelProviderRecord{ID: providerID, Name: "p", IsEnabled: true}
	baseModel := catalog.ModelRecord{
		ID: uuid.New(), ProviderID: providerID, ModelCode: "m", DisplayName: "m",
		ContextWindow: 1000, MaxOutputTokens: 100, IsEnabled: true,
	}
	otherProviderID := uuid.New()
	otherModel := baseModel
	otherModel.ID = uuid.New()
	otherModel.ProviderID = otherProviderID

	t.Run("missing model", func(t *testing.T) {
		cat := &fakeCatalog{providers: []catalog.ModelProviderRecord{enabledProvider}}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelCode: "nope"})
		if !errors.Is(err, ErrExtractionModelNotFound) {
			t.Fatalf("expected not found, got %v", err)
		}
	})

	t.Run("ambiguous model code", func(t *testing.T) {
		cat := &fakeCatalog{
			providers: []catalog.ModelProviderRecord{
				enabledProvider,
				{ID: otherProviderID, Name: "other", IsEnabled: true},
			},
			models: []catalog.ModelRecord{baseModel, otherModel},
		}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelCode: "m"})
		if !errors.Is(err, ErrExtractionModelAmbiguous) {
			t.Fatalf("expected ambiguous, got %v", err)
		}
	})

	t.Run("provider override mismatch", func(t *testing.T) {
		cat := &fakeCatalog{
			providers: []catalog.ModelProviderRecord{enabledProvider, {ID: otherProviderID, Name: "other", IsEnabled: true}},
			models:    []catalog.ModelRecord{baseModel},
		}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelCode: "m", Provider: "other"})
		if !errors.Is(err, ErrExtractionModelNotFound) {
			t.Fatalf("expected not found under override, got %v", err)
		}
	})

	t.Run("disabled model", func(t *testing.T) {
		disabled := baseModel
		disabled.IsEnabled = false
		cat := &fakeCatalog{providers: []catalog.ModelProviderRecord{enabledProvider}, models: []catalog.ModelRecord{disabled}}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelID: disabled.ID.String()})
		if !errors.Is(err, ErrExtractionModelDisabled) {
			t.Fatalf("expected disabled model, got %v", err)
		}
	})

	t.Run("secret unavailable", func(t *testing.T) {
		secretID := uuid.New()
		provider := enabledProvider
		provider.SecretID = &secretID
		cat := &fakeCatalog{providers: []catalog.ModelProviderRecord{provider}, models: []catalog.ModelRecord{baseModel}}
		secrets := &fakeSecretDecryptor{err: errors.New("permission denied for secret")}
		_, err := ResolveExtractionModel(context.Background(), cat, secrets, ModelSelector{ModelCode: "m"})
		if !errors.Is(err, ErrExtractionSecretUnavailable) {
			t.Fatalf("expected secret unavailable, got %v", err)
		}
	})

	t.Run("selector requires a reference", func(t *testing.T) {
		_, err := ResolveExtractionModel(context.Background(), &fakeCatalog{}, nil, ModelSelector{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected invalid input, got %v", err)
		}
	})
}

func stringPtrForTest(s string) *string { return &s }
