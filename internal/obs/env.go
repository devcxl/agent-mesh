package obs

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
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
//   - OTEL_TRACES_SAMPLER / OTEL_TRACES_SAMPLER_ARG -> standard sampler override
//     (always_on, always_off, traceidratio, parentbased_*). An explicit
//     ARG=0 disables tracing instead of falling back to always-sample.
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
	if sampler, ok := samplerFromEnv(); ok {
		// The standard OTEL_TRACES_SAMPLER setting wins over Config.SampleRatio.
		opts = append(opts, WithSampler(sampler))
	} else if ratio, ok := parseFloatEnv("OTEL_TRACES_SAMPLER_ARG"); ok {
		// An explicit ARG always wins over the caller default, including 0:
		// OTEL_TRACES_SAMPLER_ARG=0 means "never sample", while the Config zero
		// value means "unset" and would otherwise always-sample.
		if ratio <= 0 {
			opts = append(opts, WithSampler(sdktrace.NeverSample()))
		} else {
			cfg.SampleRatio = math.Min(ratio, 1)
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

// samplerFromEnv resolves the standard OTEL_TRACES_SAMPLER /
// OTEL_TRACES_SAMPLER_ARG pair. Unknown sampler names fall through to the
// caller-provided ratio so a typo cannot silently disable tracing.
func samplerFromEnv() (sdktrace.Sampler, bool) {
	name := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER")))
	if name == "" {
		return nil, false
	}
	ratio, hasRatio := parseFloatEnv("OTEL_TRACES_SAMPLER_ARG")
	if !hasRatio {
		ratio = 1
	}
	ratio = math.Min(math.Max(ratio, 0), 1)
	ratioBased := sdktrace.TraceIDRatioBased(ratio)

	switch name {
	case "always_on":
		return sdktrace.AlwaysSample(), true
	case "always_off":
		return sdktrace.NeverSample(), true
	case "traceidratio":
		return ratioBased, true
	case "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample()), true
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample()), true
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(ratioBased), true
	default:
		return nil, false
	}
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
