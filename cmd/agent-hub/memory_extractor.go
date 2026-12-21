package main

import (
	"context"
	"log/slog"

	"github.com/devcxl/agent-mesh/internal/hub/memory"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

// buildMemoryExtractor wires the configured extractor. The default is the
// no-network deterministic extractor; enabling llm resolves the model catalog
// row and Vault secret at startup, and any configuration/secret failure fails
// open to deterministic extraction with a warning (never a boot failure).
func buildMemoryExtractor(
	_ context.Context,
	cfg Config,
	catalogSvc *modelcatalog.Service,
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

	extractor := memory.NewLazyLLMExtractor(memory.LLMExtractorConfig{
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
	logger.Info("memory LLM extractor enabled (lazy binding resolution)",
		"model_id", cfg.MemoryModelID,
		"model_code", cfg.MemoryModelCode,
		"provider", cfg.MemoryProvider)
	return extractor
}

// buildMemoryEmbedder wires the optional embedding pipeline. When no embedding
// model is configured the worker persists memories without vectors. Resolution
// is lazy so an empty catalog never blocks startup.
func buildMemoryEmbedder(
	cfg Config,
	catalogSvc *modelcatalog.Service,
	vaultSvc *vault.Service,
	logger *slog.Logger,
) memory.Embedder {
	if cfg.MemoryEmbeddingModelID == "" && cfg.MemoryEmbeddingModelCode == "" {
		logger.Info("memory embedding pipeline disabled; memory search and extraction stay text-only")
		return nil
	}
	if catalogSvc == nil || vaultSvc == nil {
		logger.Warn("memory embedding pipeline disabled; catalog or vault service is not configured")
		return nil
	}
	logger.Info("memory embedding pipeline enabled (lazy binding resolution)",
		"model_id", cfg.MemoryEmbeddingModelID,
		"model_code", cfg.MemoryEmbeddingModelCode,
		"provider", cfg.MemoryEmbeddingProvider)
	return memory.NewLazyEmbedder(memory.LazyEmbedderConfig{
		Catalog: catalogSvc,
		Secrets: vaultSvc,
		Selector: memory.ModelSelector{
			ModelID:   cfg.MemoryEmbeddingModelID,
			ModelCode: cfg.MemoryEmbeddingModelCode,
			Provider:  cfg.MemoryEmbeddingProvider,
		},
		Logger: logger,
	})
}
