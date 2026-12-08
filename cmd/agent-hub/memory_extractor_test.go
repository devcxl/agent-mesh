package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/hub/memory"
)

func TestBuildMemoryExtractorDefaultsToDeterministic(t *testing.T) {
	extractor := buildMemoryExtractor(context.Background(), Config{MemoryExtractor: "deterministic"}, nil, nil, slog.New(slog.DiscardHandler))
	if _, ok := extractor.(memory.DeterministicExtractor); !ok {
		t.Fatalf("expected deterministic extractor, got %T", extractor)
	}
}

func TestBuildMemoryExtractorFailsOpenWhenDependenciesMissing(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	extractor := buildMemoryExtractor(context.Background(), Config{
		MemoryExtractor: "llm",
		MemoryModelCode: "test-model",
	}, nil, nil, logger)
	if _, ok := extractor.(memory.DeterministicExtractor); !ok {
		t.Fatalf("expected deterministic fail-open extractor, got %T", extractor)
	}
	if !strings.Contains(logs.String(), "using deterministic extractor") {
		t.Fatalf("expected warning log, got %s", logs.String())
	}
}
