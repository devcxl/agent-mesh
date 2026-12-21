package memory

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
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
	models    []modelcatalog.ModelRecord
	providers []modelcatalog.ModelProviderRecord
}

func (f *fakeCatalog) GetModel(_ context.Context, id uuid.UUID) (*modelcatalog.ModelRecord, error) {
	for i := range f.models {
		if f.models[i].ID == id {
			return &f.models[i], nil
		}
	}
	return nil, modelcatalog.ErrModelNotFound
}

func (f *fakeCatalog) ListModelRecords(_ context.Context, providerID *uuid.UUID, enabledOnly bool) ([]modelcatalog.ModelRecord, error) {
	out := make([]modelcatalog.ModelRecord, 0, len(f.models))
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

func (f *fakeCatalog) GetProvider(_ context.Context, id uuid.UUID) (*modelcatalog.ModelProviderRecord, error) {
	for i := range f.providers {
		if f.providers[i].ID == id {
			return &f.providers[i], nil
		}
	}
	return nil, modelcatalog.ErrProviderNotFound
}

func (f *fakeCatalog) ListProviders(_ context.Context, enabledOnly bool) ([]modelcatalog.ModelProviderRecord, error) {
	out := make([]modelcatalog.ModelProviderRecord, 0, len(f.providers))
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
		providers: []modelcatalog.ModelProviderRecord{{
			ID:               providerID,
			Name:             "opencode",
			ProviderType:     "openai_compatible",
			BaseURL:          stringPtrForTest("https://opencode.ai/inference/openai"),
			SecretID:         &secretID,
			ExtraHeadersJSON: []byte(`{"X-Tenant":"acme","ignored":7}`),
			IsEnabled:        true,
		}},
		models: []modelcatalog.ModelRecord{{
			ID:              modelID,
			ProviderID:      providerID,
			ModelCode:       "deepseek-v4.1-flash",
			DisplayName:     "DeepSeek",
			ContextWindow:   128000,
			MaxOutputTokens: 2048,
			IsEnabled:       true,
			Pricing: modelcatalog.ModelPricingMicros{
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
	enabledProvider := modelcatalog.ModelProviderRecord{ID: providerID, Name: "p", IsEnabled: true}
	baseModel := modelcatalog.ModelRecord{
		ID: uuid.New(), ProviderID: providerID, ModelCode: "m", DisplayName: "m",
		ContextWindow: 1000, MaxOutputTokens: 100, IsEnabled: true,
	}
	otherProviderID := uuid.New()
	otherModel := baseModel
	otherModel.ID = uuid.New()
	otherModel.ProviderID = otherProviderID

	t.Run("missing model", func(t *testing.T) {
		cat := &fakeCatalog{providers: []modelcatalog.ModelProviderRecord{enabledProvider}}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelCode: "nope"})
		if !errors.Is(err, ErrExtractionModelNotFound) {
			t.Fatalf("expected not found, got %v", err)
		}
	})

	t.Run("ambiguous model code", func(t *testing.T) {
		cat := &fakeCatalog{
			providers: []modelcatalog.ModelProviderRecord{
				enabledProvider,
				{ID: otherProviderID, Name: "other", IsEnabled: true},
			},
			models: []modelcatalog.ModelRecord{baseModel, otherModel},
		}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelCode: "m"})
		if !errors.Is(err, ErrExtractionModelAmbiguous) {
			t.Fatalf("expected ambiguous, got %v", err)
		}
	})

	t.Run("provider override mismatch", func(t *testing.T) {
		cat := &fakeCatalog{
			providers: []modelcatalog.ModelProviderRecord{enabledProvider, {ID: otherProviderID, Name: "other", IsEnabled: true}},
			models:    []modelcatalog.ModelRecord{baseModel},
		}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelCode: "m", Provider: "other"})
		if !errors.Is(err, ErrExtractionModelNotFound) {
			t.Fatalf("expected not found under override, got %v", err)
		}
	})

	t.Run("disabled model", func(t *testing.T) {
		disabled := baseModel
		disabled.IsEnabled = false
		cat := &fakeCatalog{providers: []modelcatalog.ModelProviderRecord{enabledProvider}, models: []modelcatalog.ModelRecord{disabled}}
		_, err := ResolveExtractionModel(context.Background(), cat, nil, ModelSelector{ModelID: disabled.ID.String()})
		if !errors.Is(err, ErrExtractionModelDisabled) {
			t.Fatalf("expected disabled model, got %v", err)
		}
	})

	t.Run("secret unavailable", func(t *testing.T) {
		secretID := uuid.New()
		provider := enabledProvider
		provider.SecretID = &secretID
		cat := &fakeCatalog{providers: []modelcatalog.ModelProviderRecord{provider}, models: []modelcatalog.ModelRecord{baseModel}}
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

func TestLazyLLMExtractorStartsWithEmptyCatalogAndResolvesLater(t *testing.T) {
	cat := &fakeCatalog{}
	lazy := NewLazyLLMExtractor(LLMExtractorConfig{
		Catalog:  cat,
		Secrets:  &fakeSecretDecryptor{plaintext: []byte("sk-lazy")},
		Selector: ModelSelector{ModelCode: "lazy-model"},
		Fallback: DeterministicExtractor{},
	})
	result, err := lazy.Extract(context.Background(), ExtractionInput{
		WorkspaceID: uuid.New(),
		Blocks:      []MessageBlock{{MessageID: uuid.New(), Role: "user", BlockType: "text", Content: "remember: lazy fallback works"}},
	})
	if err != nil {
		t.Fatalf("lazy Extract with empty catalog: %v", err)
	}
	if len(result.Candidates) != 1 {
		t.Fatalf("expected deterministic fallback candidates, got %+v", result.Candidates)
	}

	secretID, providerID, modelID := uuid.New(), uuid.New(), uuid.New()
	cat.providers = []modelcatalog.ModelProviderRecord{{
		ID: providerID, Name: "lazy-provider", ProviderType: "openai_compatible",
		BaseURL: stringPtrForTest("https://example.invalid/v1"), SecretID: &secretID, IsEnabled: true,
	}}
	cat.models = []modelcatalog.ModelRecord{{
		ID: modelID, ProviderID: providerID, ModelCode: "lazy-model", DisplayName: "Lazy",
		ContextWindow: 4096, MaxOutputTokens: 512, IsEnabled: true,
	}}
	lazy.Invalidate()
	if extractor := lazy.current(context.Background()); extractor == nil {
		t.Fatal("lazy extractor returned nil after catalog seed")
	}
	binding := lazy.Binding()
	if binding == nil || binding.ModelID != modelID || binding.APIKey != "sk-lazy" {
		t.Fatalf("unexpected lazy binding: %+v", binding)
	}
}

func TestLLMExtractorPromptCarriesRealMessageIDs(t *testing.T) {
	adapter := &captureExtractionLLM{response: LLMResponse{}}
	extractor := &LLMExtractor{LLM: adapter}
	messageID := uuid.New()
	if _, err := extractor.Extract(context.Background(), ExtractionInput{
		WorkspaceID: uuid.New(),
		Blocks: []MessageBlock{{
			MessageID: messageID, Role: "user", SeqIndex: 3, BlockType: "text", Content: "remember this",
		}},
	}); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !strings.Contains(adapter.req.Input, "msg="+messageID.String()) {
		t.Fatalf("prompt missing real message id: %q", adapter.req.Input)
	}
}

func TestWorkerDropsOutOfBatchSourceMessageIDs(t *testing.T) {
	w := &Worker{redactor: protocol.DefaultRedactor}
	valid := uuid.New()
	hallucinated := uuid.New()
	input := ExtractionInput{Blocks: []MessageBlock{{MessageID: valid, Role: "user", BlockType: "text", Content: "hi"}}}
	out := w.finalizeCandidates(input, []Candidate{
		{MemoryType: "fact", Content: "valid provenance", SourceMessageID: &valid, TrustLevel: TrustVerified},
		{MemoryType: "fact", Content: "bad provenance", SourceMessageID: &hallucinated, TrustLevel: TrustVerified},
	})
	if len(out) != 2 {
		t.Fatalf("expected both candidates kept, got %d", len(out))
	}
	if out[0].SourceMessageID == nil || *out[0].SourceMessageID != valid || out[0].TrustLevel != TrustVerified {
		t.Fatalf("valid candidate provenance lost: %+v", out[0])
	}
	if out[1].SourceMessageID != nil {
		t.Fatalf("out-of-batch source_message_id must be dropped: %+v", out[1])
	}
	if out[1].TrustLevel != TrustAgentInferred {
		t.Fatalf("candidate without user provenance must be downgraded: %s", out[1].TrustLevel)
	}
}

type fakeEmbedder struct {
	modelID uuid.UUID
	code    string
	texts   []string
	err     error
}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) (EmbeddingResult, error) {
	f.texts = append(f.texts, texts...)
	if f.err != nil {
		return EmbeddingResult{}, f.err
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = make([]float32, EmbeddingDimensions)
		vectors[i][0] = float32(i + 1)
	}
	return EmbeddingResult{Vectors: vectors, ModelID: f.modelID, ModelCode: f.code}, nil
}

func TestWorkerAttachesEmbeddingsWithModelBinding(t *testing.T) {
	embedder := &fakeEmbedder{modelID: uuid.New(), code: "embed-v1"}
	w := &Worker{embedder: embedder, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	out := w.attachEmbeddings(context.Background(), []Candidate{
		{Content: "one"}, {Content: "two", Embedding: []float32{1}},
	})
	if len(out) != 2 || len(out[0].Embedding) != EmbeddingDimensions || len(out[1].Embedding) != 1 {
		t.Fatalf("unexpected embedding attachment: %+v", out)
	}
	if out[0].EmbeddingModelID == nil || *out[0].EmbeddingModelID != embedder.modelID || out[0].EmbeddingModelCode != "embed-v1" {
		t.Fatalf("embedding binding not stamped: %+v", out[0])
	}
	if len(embedder.texts) != 1 || embedder.texts[0] != "one" {
		t.Fatalf("embedder should only receive missing vectors, got %v", embedder.texts)
	}
}

func TestOpenAIEmbedderPostsBatch(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"model":"text-embedding-3-small"`) {
			t.Errorf("unexpected request body: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]},{"embedding":[0.3,0.4]}]}`))
	}))
	defer srv.Close()

	embedder := &OpenAIEmbedder{BaseURL: srv.URL + "/v1", APIKey: "sk-test", ModelCode: "text-embedding-3-small"}
	res, err := embedder.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if gotPath != "/v1/embeddings" || gotAuth != "Bearer sk-test" {
		t.Fatalf("unexpected request path/auth: %q %q", gotPath, gotAuth)
	}
	if len(res.Vectors) != 2 || len(res.Vectors[0]) != 2 {
		t.Fatalf("unexpected vectors: %+v", res.Vectors)
	}
}
