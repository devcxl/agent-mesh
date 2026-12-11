package obs

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// TestInstrumentsEmitAllSignals records every standard instrument and verifies
// it through a ManualReader, including the bounded label sets.
func TestInstrumentsEmitAllSignals(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	p, err := New(context.Background(), Config{ServiceName: "agent-node"}, WithMetricReader(reader))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	ctx := context.Background()
	inst := p.Instruments()
	inst.RecordLeaseExpirations(ctx, "session", "reconcile", 3)
	inst.RecordActiveLeases(ctx, "worktree", 1)
	inst.RecordQueueBacklog(ctx, "session_dispatch", "queued", 42)
	inst.RecordClassificationCost(ctx, "gemini-2.5-flash", "succeeded", 0.000125)
	inst.RecordClassificationRun(ctx, "gemini-2.5-flash", "succeeded")
	inst.RecordApprovalLatency(ctx, "approved", 12.5)
	inst.RecordApprovalPending(ctx, 7)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	metrics := flattenMetrics(rm)

	expirations := requireMetric[metricdata.Sum[int64]](t, metrics, MetricLeaseExpirations)
	if len(expirations.DataPoints) != 1 || expirations.DataPoints[0].Value != 3 {
		t.Fatalf("lease expirations = %+v, want one point value 3", expirations.DataPoints)
	}
	requireAttr(t, expirations.DataPoints[0].Attributes.ToSlice(), AttrLeaseKind, "session")
	requireAttr(t, expirations.DataPoints[0].Attributes.ToSlice(), AttrReason, "reconcile")

	active := requireMetric[metricdata.Gauge[int64]](t, metrics, MetricLeaseActive)
	if len(active.DataPoints) != 1 || active.DataPoints[0].Value != 1 {
		t.Fatalf("lease active = %+v, want one point value 1", active.DataPoints)
	}
	requireAttr(t, active.DataPoints[0].Attributes.ToSlice(), AttrLeaseKind, "worktree")

	backlog := requireMetric[metricdata.Gauge[int64]](t, metrics, MetricQueueBacklog)
	// The provider primes three zero-valued series at startup; the recorded
	// session_dispatch/queued point must carry the recorded value.
	var queued *metricdata.DataPoint[int64]
	for idx := range backlog.DataPoints {
		point := &backlog.DataPoints[idx]
		if attrValue(point.Attributes.ToSlice(), AttrQueue) == "session_dispatch" &&
			attrValue(point.Attributes.ToSlice(), AttrState) == "queued" {
			queued = point
		}
	}
	if queued == nil || queued.Value != 42 {
		t.Fatalf("queue backlog = %+v, want session_dispatch/queued value 42", backlog.DataPoints)
	}

	cost := requireMetric[metricdata.Sum[float64]](t, metrics, MetricClassificationCostUSD)
	if len(cost.DataPoints) != 1 || cost.DataPoints[0].Value <= 0 {
		t.Fatalf("classification cost = %+v, want positive point", cost.DataPoints)
	}
	requireAttr(t, cost.DataPoints[0].Attributes.ToSlice(), AttrModel, "gemini-2.5-flash")
	requireAttr(t, cost.DataPoints[0].Attributes.ToSlice(), AttrOutcome, "succeeded")

	runs := requireMetric[metricdata.Sum[int64]](t, metrics, MetricClassificationRuns)
	if len(runs.DataPoints) != 1 || runs.DataPoints[0].Value != 1 {
		t.Fatalf("classification runs = %+v, want one point value 1", runs.DataPoints)
	}
	requireAttr(t, runs.DataPoints[0].Attributes.ToSlice(), AttrModel, "gemini-2.5-flash")
	requireAttr(t, runs.DataPoints[0].Attributes.ToSlice(), AttrOutcome, "succeeded")

	latency := requireMetric[metricdata.Histogram[float64]](t, metrics, MetricApprovalLatency)
	if len(latency.DataPoints) != 1 || latency.DataPoints[0].Count != 1 || latency.DataPoints[0].Sum != 12.5 {
		t.Fatalf("approval latency = %+v, want count 1 sum 12.5", latency.DataPoints)
	}
	requireAttr(t, latency.DataPoints[0].Attributes.ToSlice(), AttrDecision, "approved")

	pending := requireMetric[metricdata.Gauge[int64]](t, metrics, MetricApprovalPending)
	if len(pending.DataPoints) != 1 || pending.DataPoints[0].Value != 7 {
		t.Fatalf("approval pending = %+v, want one point value 7", pending.DataPoints)
	}
}

// TestInstrumentsPrimeZeroSeries ensures a freshly built provider exposes the
// queue/lease series that the telemetry-absent alert depends on, even before
// any traffic is recorded.
func TestInstrumentsPrimeZeroSeries(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	p, err := New(context.Background(), Config{ServiceName: "agent-hub"}, WithMetricReader(reader))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	metrics := flattenMetrics(rm)

	expirations := requireMetric[metricdata.Sum[int64]](t, metrics, MetricLeaseExpirations)
	if len(expirations.DataPoints) != 1 || expirations.DataPoints[0].Value != 0 {
		t.Fatalf("lease expirations = %+v, want one zero point", expirations.DataPoints)
	}

	backlog := requireMetric[metricdata.Gauge[int64]](t, metrics, MetricQueueBacklog)
	wantSeries := map[string]bool{
		"session_dispatch/queued":       false,
		"tag_classification/queued":     false,
		"tag_classification/running":    false,
		"tag_classification/failed":     false,
		"memory_extraction/queued":      false,
		"memory_extraction/running":     false,
		"memory_extraction/failed":      false,
		"memory_extraction/dead_letter": false,
		"delegation/dead_letter":        false,
	}
	for _, point := range backlog.DataPoints {
		attrs := point.Attributes.ToSlice()
		key := attrValue(attrs, AttrQueue) + "/" + attrValue(attrs, AttrState)
		if _, ok := wantSeries[key]; ok {
			wantSeries[key] = true
			if point.Value != 0 {
				t.Errorf("primed series %s = %d, want 0", key, point.Value)
			}
		}
	}
	for key, seen := range wantSeries {
		if !seen {
			t.Errorf("primed queue series %s missing: %+v", key, backlog.DataPoints)
		}
	}

	hubUp := requireMetric[metricdata.Gauge[int64]](t, metrics, MetricHubUp)
	if len(hubUp.DataPoints) != 1 || hubUp.DataPoints[0].Value != 1 {
		t.Fatalf("hub up = %+v, want one point value 1", hubUp.DataPoints)
	}

	pending := requireMetric[metricdata.Gauge[int64]](t, metrics, MetricApprovalPending)
	if len(pending.DataPoints) != 1 || pending.DataPoints[0].Value != 0 {
		t.Fatalf("approval pending = %+v, want one zero point", pending.DataPoints)
	}
}

func attrValue(attrs []attribute.KeyValue, key string) string {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.AsString()
		}
	}
	return ""
}

func flattenMetrics(rm metricdata.ResourceMetrics) map[string]metricdata.Aggregation {
	out := make(map[string]metricdata.Aggregation)
	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			out[metric.Name] = metric.Data
		}
	}
	return out
}

func requireAttr(t *testing.T, attrs []attribute.KeyValue, key, want string) {
	t.Helper()
	for _, kv := range attrs {
		if string(kv.Key) == key {
			if got := kv.Value.AsString(); got != want {
				t.Fatalf("attribute %q = %q, want %q", key, got, want)
			}
			return
		}
	}
	t.Fatalf("attribute %q missing from %v", key, attrs)
}

func requireMetric[T metricdata.Aggregation](t *testing.T, metrics map[string]metricdata.Aggregation, name string) T {
	t.Helper()
	raw, ok := metrics[name]
	if !ok {
		t.Fatalf("metric %q not collected", name)
	}
	typed, ok := raw.(T)
	if !ok {
		t.Fatalf("metric %q has type %T", name, raw)
	}
	return typed
}
