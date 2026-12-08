package main

import (
	"context"
	"log/slog"

	"github.com/devcxl/agent-mesh/internal/hub/catalog"
	"github.com/devcxl/agent-mesh/internal/hub/memory"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

// buildMemoryExtractor wires the configured extractor. The default is the
// no-network deterministic extractor; enabling llm resolves the model catalog
// row and Vault secret at startup, and any configuration/secret failure fails
// open to deterministic extraction with a warning (never a boot failure).
func buildMemoryExtractor(
	ctx context.Context,
	cfg Config,
	catalogSvc *catalog.Service,
	vaultSvc *vault.Service,
	logger *slog.Logger,
) memory.Extractor {
	deterministic := memory.DeterministicExtractor{}
	if cfg.MemoryExtractor != "llm" {
		return deterministic
	}
	if catalogSvc == nil || vaultSvc == nil {
		logger.Warn("memory LLM extractor unavailable; using deterministic extractor", "error", "catalog or vault service is not configured")
		return deterministic
	}

	extractor, binding, err := memory.NewLLMExtractor(ctx, memory.LLMExtractorConfig{
		Catalog: catalogSvc,
		Secrets: vaultSvc,
		Selector: memory.ModelSelector{
			ModelID:   cfg.MemoryModelID,
			ModelCode: cfg.MemoryModelCode,
			Provider:  cfg.MemoryProvider,
		},
		Logger:   logger,
		Fallback: deterministic,
	})
	if err != nil {
		logger.Warn("memory LLM extractor unavailable; using deterministic extractor", "error", err)
		return deterministic
	}
	logger.Info("memory LLM extractor enabled",
		"model_id", binding.ModelID.String(),
		"model_code", binding.ModelCode,
		"provider", binding.ProviderName,
		"provider_type", binding.ProviderType)
	return extractor
}
