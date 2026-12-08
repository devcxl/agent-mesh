package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/devcxl/agent-mesh/internal/obs"
)

// telemetryShutdownTimeout bounds the final OTel flush on SIGTERM.
const telemetryShutdownTimeout = 5 * time.Second

// initTelemetry builds the process OTel provider from the environment, registers
// it as the global provider, and installs the trace-correlated slog handler.
// Invalid exporter configuration is reported as warnings and falls back to noop.
func initTelemetry(ctx context.Context, serviceName string, logger *slog.Logger) (*obs.Provider, *slog.Logger, error) {
	provider, warnings, err := obs.NewFromEnv(ctx, obs.Config{
		ServiceName:    serviceName,
		ServiceVersion: envOrDefault("AGENT_MESH_VERSION", "dev"),
		Environment:    envOrDefault("AGENT_MESH_ENV", "production"),
		SampleRatio:    envFloat("OTEL_TRACES_SAMPLER_ARG", 0.1),
	}, obs.WithGlobalRegistration())
	if err != nil {
		return nil, logger, err
	}
	for _, warning := range warnings {
		logger.Warn(warning)
	}
	if logger = provider.SetGlobalLogger(logger); logger == nil {
		logger = slog.Default()
	}
	return provider, logger, nil
}

// shutdownTelemetry flushes and stops the provider with a bounded context.
func shutdownTelemetry(provider *obs.Provider, logger *slog.Logger) {
	if provider == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
	defer cancel()
	if err := provider.Shutdown(ctx); err != nil && logger != nil {
		logger.Warn("telemetry shutdown failed", slog.Any("error", err))
	}
}

// obsTaggingMetrics adapts obs.Instruments to the tagging package's small
// Metrics interface, keeping internal/hub/tagging independent of OTel.
type obsTaggingMetrics struct {
	instruments *obs.Instruments
}

func (m obsTaggingMetrics) RecordQueueBacklog(ctx context.Context, queue, state string, size int64) {
	m.instruments.RecordQueueBacklog(ctx, queue, state, size)
}

func (m obsTaggingMetrics) RecordClassificationRun(ctx context.Context, model, outcome string) {
	m.instruments.RecordClassificationRun(ctx, model, outcome)
}

func (m obsTaggingMetrics) RecordClassificationCost(ctx context.Context, model, outcome string, usd float64) {
	m.instruments.RecordClassificationCost(ctx, model, outcome, usd)
}

// obsApprovalMetrics adapts obs.Instruments to the approval package's Metrics
// interface.
type obsApprovalMetrics struct {
	instruments *obs.Instruments
}

func (m obsApprovalMetrics) RecordApprovalLatency(ctx context.Context, decision string, seconds float64) {
	m.instruments.RecordApprovalLatency(ctx, decision, seconds)
}

func (m obsApprovalMetrics) RecordApprovalPending(ctx context.Context, pending int64) {
	m.instruments.RecordApprovalPending(ctx, pending)
}
