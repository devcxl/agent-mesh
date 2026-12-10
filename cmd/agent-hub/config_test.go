package main

import (
	"strings"
	"testing"
)

func TestLoadConfigMemoryExtractorDefaults(t *testing.T) {
	t.Setenv("AGENT_MESH_MEMORY_EXTRACTOR", "")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_ID", "")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_CODE", "")
	t.Setenv("AGENT_MESH_MEMORY_PROVIDER", "")

	cfg := LoadConfigFromEnv()
	if cfg.MemoryExtractor != "deterministic" {
		t.Fatalf("default extractor = %q, want deterministic", cfg.MemoryExtractor)
	}
	if cfg.MemoryModelID != "" || cfg.MemoryModelCode != "" || cfg.MemoryProvider != "" {
		t.Fatalf("default memory model refs must be empty: %+v", cfg)
	}
}

func TestLoadConfigMemoryExtractorLLM(t *testing.T) {
	t.Setenv("AGENT_MESH_MEMORY_EXTRACTOR", "LLM")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_ID", "  0190f2a1-1111-7222-8333-444455556666 ")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_CODE", " deepseek-v4.1-flash ")
	t.Setenv("AGENT_MESH_MEMORY_PROVIDER", " opencode ")

	cfg := LoadConfigFromEnv()
	if cfg.MemoryExtractor != "llm" {
		t.Fatalf("extractor = %q, want llm", cfg.MemoryExtractor)
	}
	if cfg.MemoryModelID != "0190f2a1-1111-7222-8333-444455556666" {
		t.Fatalf("model id not trimmed: %q", cfg.MemoryModelID)
	}
	if cfg.MemoryModelCode != "deepseek-v4.1-flash" || cfg.MemoryProvider != "opencode" {
		t.Fatalf("unexpected refs: code=%q provider=%q", cfg.MemoryModelCode, cfg.MemoryProvider)
	}
}

func TestValidateServeA2ATicketKey(t *testing.T) {
	base := Config{
		DatabaseURL:     "postgres://example.invalid/db",
		JWTSigningKey:   strings.Repeat("k", 32),
		StorageBackend:  "local",
		MemoryExtractor: "deterministic",
	}
	// Empty A2A key is allowed and disables issuance.
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("empty A2A key rejected: %v", err)
	}
	base.A2ATicketKey = "short"
	if err := base.ValidateServe(); err == nil {
		t.Fatal("short A2A ticket key must be rejected")
	}
	base.A2ATicketKey = strings.Repeat("a", 32)
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("valid A2A key rejected: %v", err)
	}
}

func TestValidateServeVAPIDPair(t *testing.T) {
	base := Config{
		DatabaseURL:     "postgres://example.invalid/db",
		JWTSigningKey:   strings.Repeat("k", 32),
		StorageBackend:  "local",
		MemoryExtractor: "deterministic",
	}
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("missing VAPID keys must be allowed (Web Push disabled): %v", err)
	}
	base.VAPIDPublicKey = "BH_public_only"
	if err := base.ValidateServe(); err == nil {
		t.Fatal("a public key without a private key must be rejected")
	}
	base.VAPIDPrivateKey = strings.Repeat("a", 32)
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("a configured pair must pass structural validation: %v", err)
	}
}

func TestValidateServeMemoryExtractor(t *testing.T) {
	base := Config{
		DatabaseURL:    "postgres://example.invalid/db",
		JWTSigningKey:  strings.Repeat("k", 32),
		StorageBackend: "local",
	}

	base.MemoryExtractor = "deterministic"
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("deterministic config rejected: %v", err)
	}
	base.MemoryExtractor = "llm"
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("llm config rejected: %v", err)
	}
	base.MemoryExtractor = "gpu-magic"
	if err := base.ValidateServe(); err == nil {
		t.Fatal("unsupported extractor must be rejected")
	}
}
