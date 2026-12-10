package obs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type capturedRequest struct {
	path string
	body []byte
}

func TestOTLPExporterSendsTracesAndMetrics(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured []capturedRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedRequest{path: r.URL.Path, body: body})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	exporter := &otlpExporter{
		tracesURL:  server.URL + "/v1/traces",
		metricsURL: server.URL + "/v1/metrics",
		client:     server.Client(),
	}
	reader := sdkmetric.NewManualReader()
	p, err := New(context.Background(), Config{ServiceName: "agent-hub"},
		WithSpanExporter(exporter),
		WithMetricReader(reader),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()
	p.Instruments().RecordQueueBacklog(ctx, "session_dispatch", "queued", 9)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := exporter.Export(ctx, &rm); err != nil {
		t.Fatalf("Export metrics: %v", err)
	}

	spanCtx, span := p.Tracer("test").Start(ctx, "unit.span")
	traceID := span.SpanContext().TraceID().String()
	span.End()
	if spanCtx == nil {
		t.Fatal("span context nil")
	}

	// Shutdown flushes the batch span processor.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	mu.Lock()
	requests := append([]capturedRequest(nil), captured...)
	mu.Unlock()

	var sawTraces, sawMetrics bool
	for _, req := range requests {
		switch req.path {
		case "/v1/traces":
			sawTraces = true
			if !strings.Contains(string(req.body), traceID) {
				t.Errorf("trace body does not contain trace id %s: %s", traceID, req.body)
			}
		case "/v1/metrics":
			sawMetrics = true
			if !strings.Contains(string(req.body), MetricQueueBacklog) {
				t.Errorf("metrics body does not contain %q: %s", MetricQueueBacklog, req.body)
			}
		}
	}
	if !sawTraces {
		t.Errorf("no /v1/traces request captured; got %+v", paths(requests))
	}
	if !sawMetrics {
		t.Errorf("no /v1/metrics request captured; got %+v", paths(requests))
	}

	// The captured bodies must be valid OTLP/HTTP JSON.
	for _, req := range requests {
		var decoded map[string]any
		if err := json.Unmarshal(req.body, &decoded); err != nil {
			t.Fatalf("decode %s body: %v", req.path, err)
		}
	}
}

func TestOTLPTemporalityMapping(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   metricdata.Temporality
		want int
	}{
		{name: "cumulative maps to OTLP 2", in: metricdata.CumulativeTemporality, want: 2},
		{name: "delta maps to OTLP 1", in: metricdata.DeltaTemporality, want: 1},
		{name: "unspecified maps to OTLP 0", in: metricdata.Temporality(0), want: 0},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := otlpTemporality(tc.in); got != tc.want {
				t.Fatalf("otlpTemporality(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestEncodeMetricUsesOTLPTemporalityForSumAndHistogram(t *testing.T) {
	t.Parallel()

	for _, temporality := range []metricdata.Temporality{
		metricdata.CumulativeTemporality,
		metricdata.DeltaTemporality,
	} {
		want := otlpTemporality(temporality)

		sum := encodeMetric(metricdata.Metrics{
			Name: "test.sum",
			Data: metricdata.Sum[int64]{Temporality: temporality},
		})
		if sum == nil {
			t.Fatalf("encodeMetric(Sum) = nil for temporality %d", temporality)
		}
		encodedSum, ok := sum["sum"].(map[string]any)
		if !ok {
			t.Fatalf("encodeMetric(Sum) missing sum object: %+v", sum)
		}
		if got := encodedSum["aggregationTemporality"]; got != want {
			t.Errorf("sum temporality %d encoded as %v, want %d", temporality, got, want)
		}

		histogram := encodeMetric(metricdata.Metrics{
			Name: "test.histogram",
			Data: metricdata.Histogram[float64]{Temporality: temporality},
		})
		if histogram == nil {
			t.Fatalf("encodeMetric(Histogram) = nil for temporality %d", temporality)
		}
		encodedHistogram, ok := histogram["histogram"].(map[string]any)
		if !ok {
			t.Fatalf("encodeMetric(Histogram) missing histogram object: %+v", histogram)
		}
		if got := encodedHistogram["aggregationTemporality"]; got != want {
			t.Errorf("histogram temporality %d encoded as %v, want %d", temporality, got, want)
		}
	}
}

func TestNewOTLPExporterFromEnvInvalidEndpointFailsOpen(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "://not-a-url")
	exporter, warnings := newOTLPExporterFromEnv()
	if exporter != nil {
		t.Fatalf("exporter = %+v, want nil for invalid endpoint", exporter)
	}
	if len(warnings) == 0 {
		t.Fatal("expected a warning for invalid endpoint")
	}
}

func TestNewFromEnvSDKDisabled(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	provider, warnings, err := NewFromEnv(context.Background(), Config{ServiceName: "agent-node"})
	if err != nil {
		t.Fatalf("NewFromEnv: %v", err)
	}
	if provider == nil || provider.Instruments() == nil {
		t.Fatal("provider/instruments must be non-nil when SDK is disabled")
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func paths(reqs []capturedRequest) []string {
	out := make([]string, len(reqs))
	for i, req := range reqs {
		out[i] = req.path
	}
	return out
}
