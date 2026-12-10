// Package obs wires OpenTelemetry tracing and metrics plus log/slog trace
// correlation for the agent-mesh control plane and node processes.
//
// New builds a provider from caller-supplied exporters/readers for tests and
// embedding. NewFromEnv builds the production provider from standard OTel
// environment variables and enables a dependency-free OTLP/HTTP JSON exporter
// (see otlp.go); empty endpoints keep the provider on noop. The exporter uses
// only the standard library so cmd/agent-hub and cmd/agent-node stay buildable
// on GOOS=windows without pulling transport modules into go.mod.
package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

// DefaultServiceName is used when Config.ServiceName is empty.
const DefaultServiceName = "agent-mesh"

// Config holds process-scoped telemetry identity. Values are attached to every
// span/metric as the OpenTelemetry resource.
type Config struct {
	// ServiceName identifies the emitting binary, e.g. "agent-hub" or "agent-node".
	ServiceName string
	// ServiceVersion is the build version (git describe or release tag).
	ServiceVersion string
	// Environment is deployment.environment.name, e.g. "production" or "staging".
	Environment string
	// SampleRatio in (0, 1] configures root span sampling. Zero or out-of-range
	// values fall back to always-sample, which is safe for single-VPS deployments.
	SampleRatio float64
}

// Option customizes Provider construction.
type Option func(*options)

type options struct {
	spanExporter sdktrace.SpanExporter
	metricReader sdkmetric.Reader
	sampler      sdktrace.Sampler
	extraAttrs   []attribute.KeyValue
	useGlobal    bool
}

// WithSpanExporter installs a span exporter (e.g. otlptrace, an in-memory
// exporter for tests). A batch span processor is created around it.
func WithSpanExporter(exp sdktrace.SpanExporter) Option {
	return func(o *options) { o.spanExporter = exp }
}

// WithMetricReader installs a metric reader (e.g. a periodic OTLP reader or a
// manual reader for tests).
func WithMetricReader(r sdkmetric.Reader) Option {
	return func(o *options) { o.metricReader = r }
}

// WithSampler overrides the sampler derived from Config.SampleRatio.
func WithSampler(s sdktrace.Sampler) Option {
	return func(o *options) { o.sampler = s }
}

// WithResourceAttributes appends arbitrary resource attributes.
func WithResourceAttributes(attrs ...attribute.KeyValue) Option {
	return func(o *options) { o.extraAttrs = append(o.extraAttrs, attrs...) }
}

// WithGlobalRegistration registers the created providers as the OTel globals so
// code using otel.Tracer / otel.Meter picks them up. Disabled by default to keep
// tests hermetic.
func WithGlobalRegistration() Option {
	return func(o *options) { o.useGlobal = true }
}

// Provider owns the OTel tracer and meter providers plus the standard agent-mesh
// metric instruments. It is safe for concurrent use and Shutdown is idempotent.
type Provider struct {
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	instruments    *Instruments

	shutdownOnce sync.Once
	shutdownErr  error
}

// New builds a Provider. It never blocks on the network: exporters/readers are
// caller supplied. New returns an error only when the resource or metric
// instruments cannot be created.
func New(ctx context.Context, cfg Config, opts ...Option) (*Provider, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	res, err := buildResource(ctx, cfg, o.extraAttrs)
	if err != nil {
		return nil, fmt.Errorf("obs: build resource: %w", err)
	}

	tpOpts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res)}
	sampler := o.sampler
	if sampler == nil {
		sampler = samplerForRatio(cfg.SampleRatio)
	}
	tpOpts = append(tpOpts, sdktrace.WithSampler(sampler))
	if o.spanExporter != nil {
		tpOpts = append(tpOpts, sdktrace.WithBatcher(o.spanExporter))
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)

	mpOpts := []sdkmetric.Option{sdkmetric.WithResource(res)}
	if o.metricReader != nil {
		mpOpts = append(mpOpts, sdkmetric.WithReader(o.metricReader))
	}
	mp := sdkmetric.NewMeterProvider(mpOpts...)

	inst, err := newInstruments(mp.Meter(instrumentationName))
	if err != nil {
		// Drain what we already built before returning.
		_ = tp.Shutdown(ctx)
		_ = mp.Shutdown(ctx)
		return nil, fmt.Errorf("obs: create instruments: %w", err)
	}

	// Seed zero-valued series so healthy idle processes remain visible to the
	// absent() based telemetry-health alert (see instruments.go).
	inst.primeZeroSeries(ctx)

	p := &Provider{tracerProvider: tp, meterProvider: mp, instruments: inst}
	if o.useGlobal {
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
	}
	return p, nil
}

func buildResource(ctx context.Context, cfg Config, extra []attribute.KeyValue) (*resource.Resource, error) {
	name := cfg.ServiceName
	if name == "" {
		name = DefaultServiceName
	}
	attrs := []attribute.KeyValue{
		semconv.ServiceName(name),
	}
	if cfg.ServiceVersion != "" {
		attrs = append(attrs, semconv.ServiceVersion(cfg.ServiceVersion))
	}
	if cfg.Environment != "" {
		attrs = append(attrs, attribute.String(string(semconv.DeploymentEnvironmentNameKey), cfg.Environment))
	}
	attrs = append(attrs, extra...)

	// Explicit attributes are applied last so they win over env-derived values.
	return resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attrs...),
	)
}

func samplerForRatio(ratio float64) sdktrace.Sampler {
	if ratio <= 0 || ratio > 1 {
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
	if ratio >= 1 {
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
	return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
}

// Tracer returns a named tracer backed by the provider.
func (p *Provider) Tracer(name string) trace.Tracer {
	if p == nil || p.tracerProvider == nil {
		return trace.NewNoopTracerProvider().Tracer(name)
	}
	return p.tracerProvider.Tracer(name)
}

// Meter returns a named meter backed by the provider.
func (p *Provider) Meter(name string) metric.Meter {
	if p == nil || p.meterProvider == nil {
		return metricnoop.NewMeterProvider().Meter(name)
	}
	return p.meterProvider.Meter(name)
}

// Instruments exposes the standard agent-mesh metric instruments.
func (p *Provider) Instruments() *Instruments {
	if p == nil {
		return nil
	}
	return p.instruments
}

// Shutdown flushes and stops both providers. It is idempotent: subsequent calls
// return the first result without touching already-closed providers.
func (p *Provider) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.shutdownOnce.Do(func() {
		var errs []error
		if p.meterProvider != nil {
			if err := p.meterProvider.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("obs: shutdown meter provider: %w", err))
			}
		}
		if p.tracerProvider != nil {
			if err := p.tracerProvider.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("obs: shutdown tracer provider: %w", err))
			}
		}
		p.shutdownErr = errors.Join(errs...)
	})
	return p.shutdownErr
}

// SetGlobalLogger installs a slog.Logger whose handler injects trace_id/span_id
// into every record logged with a traced context. It returns the derived logger.
func (p *Provider) SetGlobalLogger(base *slog.Logger) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	logger := slog.New(NewHandler(base.Handler()))
	slog.SetDefault(logger)
	return logger
}
