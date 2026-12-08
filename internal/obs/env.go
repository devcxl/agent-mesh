package obs

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// metricExportInterval is the OTLP metric flush cadence used when a metric
// endpoint is configured.
const metricExportInterval = 60 * time.Second

// NewFromEnv builds a Provider using standard OpenTelemetry environment
// variables. It is the process-level entry point for cmd/agent-hub and
// cmd/agent-node:
//
//   - OTEL_SDK_DISABLED=true -> no exporters; instruments remain safe no-ops.
//   - OTEL_EXPORTER_OTLP_ENDPOINT / *_TRACES_ENDPOINT / *_METRICS_ENDPOINT ->
//     OTLP/HTTP JSON exporting for the configured signals.
//   - OTEL_EXPORTER_OTLP_HEADERS -> extra export headers (comma-separated k=v).
//   - OTEL_TRACES_SAMPLER_ARG -> trace sample ratio when Config.SampleRatio is 0.
//
// Bad exporter configuration never aborts startup: the affected signal is
// disabled and a human-readable warning is returned for the caller to log.
func NewFromEnv(ctx context.Context, cfg Config, opts ...Option) (*Provider, []string, error) {
	var warnings []string

	if strings.TrimSpace(cfg.ServiceName) == "" {
		cfg.ServiceName = strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	}
	if strings.TrimSpace(cfg.Environment) == "" {
		cfg.Environment = strings.TrimSpace(os.Getenv("OTEL_DEPLOYMENT_ENVIRONMENT"))
	}
	if cfg.SampleRatio == 0 {
		if ratio, ok := parseFloatEnv("OTEL_TRACES_SAMPLER_ARG"); ok {
			cfg.SampleRatio = ratio
		}
	}

	if envTruthy("OTEL_SDK_DISABLED") {
		p, err := New(ctx, cfg, opts...)
		return p, warnings, err
	}

	exporter, exporterWarnings := newOTLPExporterFromEnv()
	warnings = append(warnings, exporterWarnings...)
	if exporter != nil {
		if exporter.hasTraces() {
			opts = append(opts, WithSpanExporter(exporter))
		}
		if exporter.hasMetrics() {
			opts = append(opts, WithMetricReader(
				sdkmetric.NewPeriodicReader(exporter, sdkmetric.WithInterval(metricExportInterval)),
			))
		}
	}

	p, err := New(ctx, cfg, opts...)
	return p, warnings, err
}

func envTruthy(key string) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return false
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false
	}
	return value
}
