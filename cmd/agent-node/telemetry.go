package main

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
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
		ServiceVersion: envOr("AGENT_MESH_VERSION", "dev"),
		Environment:    envOr("AGENT_MESH_ENV", "production"),
		SampleRatio:    telemetrySampleRatio(),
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

func telemetrySampleRatio() float64 {
	const fallback = 0.1
	raw := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG"))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return value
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

// obsLeaseMetrics adapts obs.Instruments to the lease package's Metrics
// interface, keeping internal/node/lease independent of OTel.
type obsLeaseMetrics struct {
	instruments *obs.Instruments
}

func (m obsLeaseMetrics) RecordActiveLease(ctx context.Context, leaseKind string, active int64) {
	m.instruments.RecordActiveLeases(ctx, leaseKind, active)
}
