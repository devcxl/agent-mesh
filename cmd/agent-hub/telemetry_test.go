package main

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
)

func TestInitTelemetryNoopWiring(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	provider, gotLogger, err := initTelemetry(context.Background(), "agent-hub", logger)
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	if provider == nil || provider.Instruments() == nil {
		t.Fatal("provider/instruments must be non-nil")
	}
	if gotLogger == nil {
		t.Fatal("logger must be non-nil")
	}
	// The adapter methods must be safe even when installed on instruments.
	obsTaggingMetrics{instruments: provider.Instruments()}.RecordClassificationRun(context.Background(), "model", "succeeded")
	obsApprovalMetrics{instruments: provider.Instruments()}.RecordApprovalPending(context.Background(), 0)
	shutdownTelemetry(provider, gotLogger)
}
