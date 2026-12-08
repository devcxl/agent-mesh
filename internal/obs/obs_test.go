package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestProviderInitAndShutdownIdempotent(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	exp := tracetest.NewInMemoryExporter()

	p, err := New(context.Background(), Config{
		ServiceName:    "agent-hub",
		ServiceVersion: "test",
		Environment:    "test",
		SampleRatio:    1,
	}, WithMetricReader(reader), WithSpanExporter(exp))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.Instruments() == nil {
		t.Fatal("Instruments() = nil")
	}
	if p.Tracer("test") == nil {
		t.Fatal("Tracer() = nil")
	}
	if p.Meter("test") == nil {
		t.Fatal("Meter() = nil")
	}

	// Shutdown must be safe to call repeatedly and return the same (nil) result.
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("third Shutdown: %v", err)
	}
}

func TestProviderRecordsMetrics(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	p, err := New(context.Background(), Config{ServiceName: "agent-node"}, WithMetricReader(reader))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	ctx := context.Background()
	inst := p.Instruments()
	inst.RecordLeaseExpiration(ctx, "worktree", "lease_expired")
	inst.RecordQueueBacklog(ctx, "tag_classification", "queued", 42)
	inst.RecordClassificationCost(ctx, "gemini-2.5-flash", "succeeded", 0.000125)
	inst.RecordApprovalLatency(ctx, "approved", 12.5)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	got := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = true
		}
	}
	for _, want := range []string{
		MetricLeaseExpirations,
		MetricQueueBacklog,
		MetricClassificationCostUSD,
		MetricApprovalLatency,
	} {
		if !got[want] {
			t.Errorf("metric %q not collected; got %v", want, got)
		}
	}
}

func TestSlogTraceCorrelation(t *testing.T) {
	t.Parallel()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	var buf bytes.Buffer
	logger := slog.New(NewHandler(slog.NewJSONHandler(&buf, nil)))

	ctx, span := tp.Tracer("test").Start(context.Background(), "unit")
	sc := span.SpanContext()
	logger.InfoContext(ctx, "hello", slog.Int("n", 1))
	span.End()

	if !sc.IsValid() {
		t.Fatal("span context invalid")
	}

	var out map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &out); err != nil {
		t.Fatalf("decode log: %v; raw=%q", err, buf.String())
	}
	if out[LogKeyTraceID] != sc.TraceID().String() {
		t.Errorf("trace_id = %v, want %s", out[LogKeyTraceID], sc.TraceID())
	}
	if out[LogKeySpanID] != sc.SpanID().String() {
		t.Errorf("span_id = %v, want %s", out[LogKeySpanID], sc.SpanID())
	}
	if out["msg"] != "hello" {
		t.Errorf("msg = %v, want hello", out["msg"])
	}
}

func TestSlogWithoutTraceContext(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(NewHandler(slog.NewJSONHandler(&buf, nil)))
	logger.Info("no span")

	var out map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &out); err != nil {
		t.Fatalf("decode log: %v", err)
	}
	if _, ok := out[LogKeyTraceID]; ok {
		t.Errorf("unexpected trace_id without span context: %v", out)
	}
}

func TestTraceAttrs(t *testing.T) {
	t.Parallel()

	if attrs := TraceAttrs(context.Background()); attrs != nil {
		t.Fatalf("TraceAttrs(background) = %v, want nil", attrs)
	}

	sc, err := SpanContextFromID(
		"4bf92f3577b34da6a3ce929d0e0e4736",
		"00f067aa0ba902b7",
	)
	if err != nil {
		t.Fatalf("SpanContextFromID: %v", err)
	}
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), sc)
	attrs := TraceAttrs(ctx)
	if len(attrs) != 2 {
		t.Fatalf("TraceAttrs len = %d, want 2", len(attrs))
	}
	if attrs[0].Value.String() != sc.TraceID().String() {
		t.Errorf("trace_id attr = %s, want %s", attrs[0].Value.String(), sc.TraceID())
	}
}
