package memory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestMemoryLLMExtractionPersistsTrustProvenanceAndCost(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	// Give the extraction run real secret material to redact before the cloud call.
	if _, err := sysPool.Exec(ctx,
		`UPDATE message_blocks SET content = $2 WHERE message_id = $1`,
		f.messageAID,
		"remember: alpha workspace memo with key sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456",
	); err != nil {
		t.Fatalf("update message block: %v", err)
	}

	payload := `{"memories":[{"memory_type":"fact","content":"deploy key sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456",` +
		`"importance":9,"confidence":0.95,"trust_level":"verified","source_message_id":"` + f.messageAID.String() + `"}]}`
	provider := &fakeChatProvider{events: []chat.StreamEvent{
		{Type: chat.EventTextDelta, Text: payload},
		{Type: chat.EventUsage, Usage: &chat.TokenUsage{InputTokens: 1_000_000, OutputTokens: 2_000_000}},
		{Type: chat.EventCompleted},
	}}
	modelID := f.modelID
	extractor := &LLMExtractor{
		LLM: &ChatExtractionLLM{
			Provider:        provider,
			ModelCode:       f.modelCode,
			MaxOutputTokens: 512,
			Timeout:         5 * time.Second,
			Pricing: ModelPricing{
				InputPer1MUSD:  protocol.USDAmount(1_000_000),
				OutputPer1MUSD: protocol.USDAmount(2_000_000),
			},
		},
		ModelID: &modelID,
	}
	worker, err := NewWorker(WorkerConfig{
		Pool:        appPool,
		Extractor:   extractor,
		WorkerID:    "mem-it-llm-" + uuid.NewString()[:8],
		Lease:       time.Minute,
		MaxAttempts: 2,
		BatchSize:   1,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	runID, enqueued, err := worker.Enqueue(ctx, f.sessionAID)
	if err != nil || !enqueued {
		t.Fatalf("Enqueue: id=%s enqueued=%v err=%v", runID, enqueued, err)
	}
	stats, err := worker.ProcessOnce(ctx)
	if err != nil || stats.Succeeded != 1 {
		t.Fatalf("ProcessOnce: stats=%+v err=%v", stats, err)
	}

	for _, block := range provider.req.Messages[0].Blocks {
		if strings.Contains(block.Text, "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456") {
			t.Fatalf("provider observed unredacted input: %q", block.Text)
		}
	}

	var (
		content        string
		trustLevel     string
		sourceMessage  *uuid.UUID
		metadata       []byte
		runStatus      string
		costUSD        string
		runModelID     *uuid.UUID
		tokenUsageJSON []byte
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT content, trust_level, source_message_id, metadata
		FROM memories
		WHERE workspace_id = $1 AND content ILIKE '%deploy key%'
		ORDER BY created_at DESC
		LIMIT 1`, f.wsAID,
	).Scan(&content, &trustLevel, &sourceMessage, &metadata); err != nil {
		t.Fatalf("query persisted memory: %v", err)
	}
	if strings.Contains(content, "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456") || !strings.Contains(content, "[REDACTED]") {
		t.Fatalf("persisted content not redacted: %q", content)
	}
	if trustLevel != TrustAgentInferred {
		t.Fatalf("model-asserted verified trust must be clamped, got %s", trustLevel)
	}
	if sourceMessage == nil || *sourceMessage != f.messageAID {
		t.Fatalf("source message provenance lost: %v", sourceMessage)
	}
	var metadataMap map[string]any
	if err := json.Unmarshal(metadata, &metadataMap); err != nil || metadataMap["extractor"] != "llm" {
		t.Fatalf("metadata missing llm extractor: %s", metadata)
	}

	if err := sysPool.QueryRow(ctx, `
		SELECT status, cost_usd::text, model_id, token_usage
		FROM memory_extraction_runs
		WHERE id = $1`, runID,
	).Scan(&runStatus, &costUSD, &runModelID, &tokenUsageJSON); err != nil {
		t.Fatalf("query extraction run: %v", err)
	}
	if runStatus != "succeeded" {
		t.Fatalf("run status = %s", runStatus)
	}
	if costUSD != "5.000000" {
		t.Fatalf("cost accounting = %s, want 5.000000", costUSD)
	}
	if runModelID == nil || *runModelID != f.modelID {
		t.Fatalf("run model id not persisted: %v", runModelID)
	}
	var usageJSON map[string]any
	if err := json.Unmarshal(tokenUsageJSON, &usageJSON); err != nil || usageJSON["input_tokens"] != float64(1000000) {
		t.Fatalf("token usage not persisted: %s", tokenUsageJSON)
	}
}

func TestMemoryLLMFallbackPersistsDeterministicMemories(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	failing := &LLMExtractor{LLM: &captureExtractionLLM{err: errors.New("provider unavailable")}}
	extractor := FallbackExtractor{
		Primary:  failing,
		Fallback: DeterministicExtractor{},
		Label:    "llm",
	}
	worker, err := NewWorker(WorkerConfig{
		Pool:        appPool,
		Extractor:   extractor,
		WorkerID:    "mem-it-fallback-" + uuid.NewString()[:8],
		Lease:       time.Minute,
		MaxAttempts: 2,
		BatchSize:   1,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	runID, enqueued, err := worker.Enqueue(ctx, f.sessionAID)
	if err != nil || !enqueued {
		t.Fatalf("Enqueue: id=%s enqueued=%v err=%v", runID, enqueued, err)
	}
	stats, err := worker.ProcessOnce(ctx)
	if err != nil || stats.Succeeded != 1 {
		t.Fatalf("ProcessOnce: stats=%+v err=%v", stats, err)
	}

	var (
		content    string
		trustLevel string
		metadata   []byte
		runStatus  string
		modelID    *uuid.UUID
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT content, trust_level, metadata
		FROM memories
		WHERE workspace_id = $1 AND content = 'alpha workspace memo'
		ORDER BY created_at DESC
		LIMIT 1`, f.wsAID,
	).Scan(&content, &trustLevel, &metadata); err != nil {
		t.Fatalf("query fallback memory: %v", err)
	}
	if trustLevel != TrustVerified {
		t.Fatalf("user-sourced deterministic memory should be verified, got %s", trustLevel)
	}
	var metadataMap map[string]any
	if err := json.Unmarshal(metadata, &metadataMap); err != nil || metadataMap["extractor"] != "deterministic" {
		t.Fatalf("deterministic metadata missing: %s", metadata)
	}
	if err := sysPool.QueryRow(ctx, `
		SELECT status, model_id FROM memory_extraction_runs WHERE id = $1`, runID,
	).Scan(&runStatus, &modelID); err != nil {
		t.Fatalf("query fallback run: %v", err)
	}
	if runStatus != "succeeded" || modelID != nil {
		t.Fatalf("fallback run state = %s model=%v", runStatus, modelID)
	}
}

func TestMemoryExtractionModelCatalogAndVaultResolution(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	seedMemoryFixtures(t, sysPool)
	ctx := context.Background()
	db.LockSecretsGlobal(t, appPool)

	keyring, err := vault.NewKeyring("it-"+uuid.NewString()[:8], []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	vaultSvc, err := vault.NewService(appPool, keyring)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	secretID := uuid.New()
	plaintextKey := "sk-it-" + uuid.NewString()
	if _, err := vaultSvc.EncryptAndStoreSystem(ctx, vault.CreateSecretInput{
		ID:         secretID,
		Name:       "memory-it-key-" + uuid.NewString(),
		SecretType: "api_key",
		Plaintext:  []byte(plaintextKey),
	}); err != nil {
		t.Fatalf("EncryptAndStoreSystem: %v", err)
	}

	catalogSvc, err := modelcatalog.NewService(appPool)
	if err != nil {
		t.Fatalf("modelcatalog.NewService: %v", err)
	}
	providerID, modelID := uuid.New(), uuid.New()
	providerName := "memory-it-provider-" + uuid.NewString()
	modelCode := "memory-it-model-" + uuid.NewString()
	if _, err := catalogSvc.UpsertProvider(ctx, modelcatalog.ModelProviderInput{
		ID:               providerID,
		Name:             providerName,
		ProviderType:     "openai_compatible",
		BaseURL:          "https://opencode.ai/inference/openai",
		SecretID:         &secretID,
		ExtraHeadersJSON: `{"X-Memory-Test":"1"}`,
		IsEnabled:        true,
	}); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	if _, err := catalogSvc.UpsertModelRecord(ctx, modelcatalog.ModelInput{
		ID:              modelID,
		ProviderID:      providerID,
		ModelCode:       modelCode,
		DisplayName:     "Memory Test Model",
		ContextWindow:   8192,
		MaxOutputTokens: 512,
		Pricing: modelcatalog.ModelPricingMicros{
			InputUSD:  protocol.USDAmount(100_000),
			OutputUSD: protocol.USDAmount(200_000),
		},
		IsEnabled: true,
	}); err != nil {
		t.Fatalf("UpsertModelRecord: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := db.WithSystemTx(cleanupCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, secretID)
			return err
		}); err != nil {
			t.Errorf("cleanup extraction model fixtures: %v", err)
		}
	})

	binding, err := ResolveExtractionModel(ctx, catalogSvc, vaultSvc, ModelSelector{
		ModelCode: modelCode,
		Provider:  providerName,
	})
	if err != nil {
		t.Fatalf("ResolveExtractionModel: %v", err)
	}
	if binding.ModelID != modelID || binding.ModelCode != modelCode {
		t.Fatalf("unexpected model binding: %+v", binding)
	}
	if binding.APIKey != plaintextKey {
		t.Fatalf("vault secret not decrypted into binding")
	}
	if binding.ExtraHeaders["X-Memory-Test"] != "1" {
		t.Fatalf("provider headers not mapped: %+v", binding.ExtraHeaders)
	}
	if binding.Pricing.OutputPer1MUSD != protocol.USDAmount(200_000) {
		t.Fatalf("pricing not mapped: %+v", binding.Pricing)
	}
}
