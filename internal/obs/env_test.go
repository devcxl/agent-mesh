package obs

import (
	"context"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSamplerFromEnv(t *testing.T) {
	cases := []struct {
		name    string
		sampler string
		arg     string
		ok      bool
		sampled bool
	}{
		{name: "unset", ok: false},
		{name: "always off", sampler: "always_off", ok: true, sampled: false},
		{name: "always on", sampler: "always_on", ok: true, sampled: true},
		{name: "trace ratio zero never samples", sampler: "traceidratio", arg: "0", ok: true, sampled: false},
		{name: "trace ratio one samples", sampler: "traceidratio", arg: "1", ok: true, sampled: true},
		{name: "parent based off", sampler: "parentbased_always_off", ok: true, sampled: false},
		{name: "unknown falls back to ratio", sampler: "definitely_not_a_sampler", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER", tc.sampler)
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tc.arg)

			sampler, ok := samplerFromEnv()
			if ok != tc.ok {
				t.Fatalf("samplerFromEnv ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				if sampler != nil {
					t.Fatalf("samplerFromEnv returned %v for unsupported config", sampler)
				}
				return
			}
			if got := spanSampled(t, sampler); got != tc.sampled {
				t.Fatalf("sampled = %v, want %v", got, tc.sampled)
			}
		})
	}
}

func TestSamplerArgMatrix(t *testing.T) {
	cases := []struct {
		name         string
		arg          string
		wantContains string
	}{
		{name: "unset defaults to full ratio", arg: "", wantContains: "TraceIDRatioBased{1}"},
		{name: "zero means zero percent", arg: "0", wantContains: "TraceIDRatioBased{0}"},
		{name: "half", arg: "0.5", wantContains: "TraceIDRatioBased{0.5}"},
		{name: "one", arg: "1", wantContains: "TraceIDRatioBased{1}"},
		{name: "invalid falls back to full ratio", arg: "not-a-number", wantContains: "TraceIDRatioBased{1}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER", "traceidratio")
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tc.arg)
			sampler, ok := samplerFromEnv()
			if !ok {
				t.Fatal("samplerFromEnv did not resolve traceidratio")
			}
			if got := sampler.Description(); !strings.Contains(got, tc.wantContains) {
				t.Fatalf("sampler description = %q, want it to contain %q", got, tc.wantContains)
			}
		})
	}
}

func TestNewFromEnvExplicitZeroRatioDisablesSampling(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0")
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	exp := tracetest.NewInMemoryExporter()
	// cmd/agent-hub passes envFloat("OTEL_TRACES_SAMPLER_ARG", 0.1), so an
	// explicit 0 reaches Config.SampleRatio as 0; a caller may also leave the
	// default 0.1 in place. Both must honour the explicit 0.
	for _, cfgRatio := range []float64{0, 0.1} {
		provider, _, err := NewFromEnv(context.Background(), Config{ServiceName: "agent-hub", SampleRatio: cfgRatio}, WithSpanExporter(exp))
		if err != nil {
			t.Fatalf("NewFromEnv(SampleRatio=%v): %v", cfgRatio, err)
		}

		_, span := provider.Tracer("test").Start(context.Background(), "sampled.span")
		span.End()
		if span.SpanContext().IsSampled() {
			t.Fatalf("OTEL_TRACES_SAMPLER_ARG=0 with Config.SampleRatio=%v must disable sampling, not always-sample", cfgRatio)
		}
		_ = provider.Shutdown(context.Background())
	}
}

func TestNewFromEnvSamplerNameOverridesRatio(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0")
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	exp := tracetest.NewInMemoryExporter()
	provider, _, err := NewFromEnv(context.Background(), Config{ServiceName: "agent-hub"}, WithSpanExporter(exp))
	if err != nil {
		t.Fatalf("NewFromEnv: %v", err)
	}
	defer func() { _ = provider.Shutdown(context.Background()) }()

	_, span := provider.Tracer("test").Start(context.Background(), "sampled.span")
	span.End()
	if !span.SpanContext().IsSampled() {
		t.Fatal("OTEL_TRACES_SAMPLER=always_on must override ARG=0")
	}
}

func spanSampled(t *testing.T, sampler sdktrace.Sampler) bool {
	t.Helper()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	_, span := tp.Tracer("test").Start(context.Background(), "probe")
	defer span.End()
	return span.SpanContext().IsSampled()
}
