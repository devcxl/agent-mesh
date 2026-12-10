package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	// defaultOTLPTimeout bounds a single OTLP/HTTP export.
	defaultOTLPTimeout = 10 * time.Second
	// maxOTLPResponseBytes bounds the error body read from a failed export.
	maxOTLPResponseBytes = 4 << 10
)

// otlpExporter is a dependency-free OTLP/HTTP JSON exporter for traces and
// metrics. The repository intentionally keeps transport dependencies out of the
// control plane; this exporter covers the standard OTLP HTTP endpoints so a
// deployment that sets OTEL_EXPORTER_OTLP_ENDPOINT actually emits telemetry.
//
// It implements both sdktrace.SpanExporter and sdkmetric.Exporter. Shutdown is
// idempotent because the same instance may be owned by both providers.
type otlpExporter struct {
	tracesURL  string
	metricsURL string
	headers    map[string]string
	client     *http.Client
}

var (
	_ sdktrace.SpanExporter = (*otlpExporter)(nil)
	_ sdkmetric.Exporter    = (*otlpExporter)(nil)
)

func (e *otlpExporter) hasTraces() bool  { return e != nil && e.tracesURL != "" }
func (e *otlpExporter) hasMetrics() bool { return e != nil && e.metricsURL != "" }

// ExportSpans serializes spans as OTLP/HTTP JSON.
func (e *otlpExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if !e.hasTraces() || len(spans) == 0 {
		return nil
	}
	body, err := encodeTraceRequest(spans)
	if err != nil {
		return err
	}
	return e.post(ctx, e.tracesURL, body)
}

// Export serializes metric data as OTLP/HTTP JSON.
func (e *otlpExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if !e.hasMetrics() || rm == nil {
		return nil
	}
	body, err := encodeMetricRequest(rm)
	if err != nil {
		return err
	}
	return e.post(ctx, e.metricsURL, body)
}

// ForceFlush is a no-op: Export already sends synchronously.
func (e *otlpExporter) ForceFlush(context.Context) error { return nil }

// Shutdown is a no-op. The same exporter may be shared by the span processor
// and the periodic metric reader; keeping it stateless ensures the meter
// provider shutting down first cannot drop the final trace batch.
func (e *otlpExporter) Shutdown(context.Context) error { return nil }

// Temporality reports cumulative aggregation, the standard OTLP default.
func (e *otlpExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

// Aggregation uses the SDK default aggregation for every instrument.
func (e *otlpExporter) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}

func (e *otlpExporter) post(ctx context.Context, target string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("obs: build otlp request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range e.headers {
		req.Header.Set(key, value)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("obs: otlp export: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxOTLPResponseBytes))
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxOTLPResponseBytes))
	return fmt.Errorf("obs: otlp export status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
}

// newOTLPExporterFromEnv builds an exporter from standard OTLP environment
// variables. It never blocks on the network and returns warnings instead of
// failing the process when a configured endpoint is invalid.
func newOTLPExporterFromEnv() (*otlpExporter, []string) {
	var warnings []string

	// A disabled SDK or an explicit "none" exporter for both signals leaves the
	// provider with no reader/exporter (noop), which is the safe default.
	base := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	tracesURL := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	metricsURL := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"))
	headers, headerWarnings := parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"))
	warnings = append(warnings, headerWarnings...)

	if base != "" {
		if tracesURL == "" {
			tracesURL = joinOTLPPath(base, "/v1/traces")
		}
		if metricsURL == "" {
			metricsURL = joinOTLPPath(base, "/v1/metrics")
		}
	}
	if signalDisabled("OTEL_TRACES_EXPORTER") {
		tracesURL = ""
	}
	if signalDisabled("OTEL_METRICS_EXPORTER") {
		metricsURL = ""
	}

	tracesURL, ok := validateOTLPEndpoint("traces", tracesURL, &warnings)
	if !ok {
		tracesURL = ""
	}
	metricsURL, ok = validateOTLPEndpoint("metrics", metricsURL, &warnings)
	if !ok {
		metricsURL = ""
	}
	if tracesURL == "" && metricsURL == "" {
		return nil, warnings
	}

	client := &http.Client{Timeout: defaultOTLPTimeout}
	return &otlpExporter{
		tracesURL:  tracesURL,
		metricsURL: metricsURL,
		headers:    headers,
		client:     client,
	}, warnings
}

func joinOTLPPath(base, path string) string {
	return strings.TrimRight(base, "/") + path
}

func signalDisabled(envKey string) bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(envKey)), "none")
}

func parseOTLPHeaders(raw string) (map[string]string, []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	headers := make(map[string]string)
	var warnings []string
	for _, pair := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			warnings = append(warnings, "obs: ignoring malformed OTEL_EXPORTER_OTLP_HEADERS entry")
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			continue
		}
		headers[key] = value
	}
	if len(headers) == 0 {
		return nil, warnings
	}
	return headers, warnings
}

func validateOTLPEndpoint(signal, raw string, warnings *[]string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", true
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		*warnings = append(*warnings, fmt.Sprintf("obs: invalid %s OTLP endpoint %q; %s telemetry disabled", signal, raw, signal))
		return "", false
	}
	return raw, true
}

// encodeTraceRequest groups spans by resource and instrumentation scope into the
// OTLP/HTTP JSON shape.
func encodeTraceRequest(spans []sdktrace.ReadOnlySpan) ([]byte, error) {
	type resourceGroup struct {
		res    *resource.Resource
		scopes map[string][]map[string]any
	}
	groups := make(map[*resource.Resource]*resourceGroup)
	order := make([]*resourceGroup, 0, 1)
	for _, span := range spans {
		if span == nil {
			continue
		}
		res := span.Resource()
		group := groups[res]
		if group == nil {
			group = &resourceGroup{res: res, scopes: make(map[string][]map[string]any)}
			groups[res] = group
			order = append(order, group)
		}
		scope := span.InstrumentationScope()
		key := scope.Name + "\x00" + scope.Version
		group.scopes[key] = append(group.scopes[key], encodeSpan(span))
	}

	resourceSpans := make([]map[string]any, 0, len(order))
	for _, group := range order {
		scopeSpans := make([]map[string]any, 0, len(group.scopes))
		for key, encoded := range group.scopes {
			name, version, _ := strings.Cut(key, "\x00")
			scopeSpans = append(scopeSpans, map[string]any{
				"scope": map[string]any{"name": name, "version": version},
				"spans": encoded,
			})
		}
		resourceSpans = append(resourceSpans, map[string]any{
			"resource":   map[string]any{"attributes": encodeAttributes(resourceAttributes(group.res))},
			"scopeSpans": scopeSpans,
			"schemaUrl":  "",
		})
	}
	return json.Marshal(map[string]any{"resourceSpans": resourceSpans})
}

func resourceAttributes(res *resource.Resource) []attribute.KeyValue {
	if res == nil {
		return nil
	}
	return res.Attributes()
}

func encodeSpan(span sdktrace.ReadOnlySpan) map[string]any {
	sc := span.SpanContext()
	out := map[string]any{
		"traceId":                sc.TraceID().String(),
		"spanId":                 sc.SpanID().String(),
		"name":                   span.Name(),
		"kind":                   int(span.SpanKind()),
		"startTimeUnixNano":      strconv.FormatInt(span.StartTime().UnixNano(), 10),
		"endTimeUnixNano":        strconv.FormatInt(span.EndTime().UnixNano(), 10),
		"droppedAttributesCount": span.DroppedAttributes(),
	}
	if parent := span.Parent(); parent.IsValid() {
		out["parentSpanId"] = parent.SpanID().String()
	}
	if attrs := encodeAttributes(span.Attributes()); len(attrs) > 0 {
		out["attributes"] = attrs
	}
	if status := encodeSpanStatus(span.Status()); status != nil {
		out["status"] = status
	}
	if events := encodeSpanEvents(span.Events()); len(events) > 0 {
		out["events"] = events
	}
	return out
}

func encodeSpanStatus(status sdktrace.Status) map[string]any {
	switch status.Code {
	case codes.Ok:
		return map[string]any{"code": 1}
	case codes.Error:
		msg := status.Description
		if msg == "" {
			msg = "error"
		}
		return map[string]any{"code": 2, "message": msg}
	default:
		return nil
	}
}

func encodeSpanEvents(events []sdktrace.Event) []map[string]any {
	out := make([]map[string]any, 0, len(events))
	for _, event := range events {
		item := map[string]any{
			"name":                   event.Name,
			"timeUnixNano":           strconv.FormatInt(event.Time.UnixNano(), 10),
			"droppedAttributesCount": event.DroppedAttributeCount,
		}
		if attrs := encodeAttributes(event.Attributes); len(attrs) > 0 {
			item["attributes"] = attrs
		}
		out = append(out, item)
	}
	return out
}

// encodeMetricRequest converts the SDK metric data model into OTLP/HTTP JSON.
func encodeMetricRequest(rm *metricdata.ResourceMetrics) ([]byte, error) {
	scopeMetrics := make([]map[string]any, 0, len(rm.ScopeMetrics))
	for _, scope := range rm.ScopeMetrics {
		metrics := make([]map[string]any, 0, len(scope.Metrics))
		for _, metric := range scope.Metrics {
			if encoded := encodeMetric(metric); encoded != nil {
				metrics = append(metrics, encoded)
			}
		}
		scopeMetrics = append(scopeMetrics, map[string]any{
			"scope": map[string]any{
				"name":    scope.Scope.Name,
				"version": scope.Scope.Version,
			},
			"metrics":   metrics,
			"schemaUrl": "",
		})
	}
	body := map[string]any{
		"resourceMetrics": []map[string]any{{
			"resource":     map[string]any{"attributes": encodeAttributes(resourceAttributes(rm.Resource))},
			"scopeMetrics": scopeMetrics,
			"schemaUrl":    "",
		}},
	}
	return json.Marshal(body)
}

// otlpTemporality maps the Go SDK's metricdata.Temporality to the OTLP wire
// enum. The two enums are not interchangeable: the SDK defines
// CumulativeTemporality=1 and DeltaTemporality=2, while OTLP/JSON defines
// DELTA=1 and CUMULATIVE=2. Casting the SDK value directly inverts the signal
// and makes cumulative backends double-count.
func otlpTemporality(t metricdata.Temporality) int {
	switch t {
	case metricdata.CumulativeTemporality:
		return 2 // AGGREGATION_TEMPORALITY_CUMULATIVE
	case metricdata.DeltaTemporality:
		return 1 // AGGREGATION_TEMPORALITY_DELTA
	default:
		return 0 // AGGREGATION_TEMPORALITY_UNSPECIFIED
	}
}

func encodeMetric(metric metricdata.Metrics) map[string]any {
	out := map[string]any{
		"name": metric.Name,
		"unit": metric.Unit,
	}
	if metric.Description != "" {
		out["description"] = metric.Description
	}

	switch data := metric.Data.(type) {
	case metricdata.Gauge[int64]:
		out["gauge"] = map[string]any{"dataPoints": encodeGaugePoints(data.DataPoints)}
	case metricdata.Gauge[float64]:
		out["gauge"] = map[string]any{"dataPoints": encodeGaugeFloatPoints(data.DataPoints)}
	case metricdata.Sum[int64]:
		out["sum"] = map[string]any{
			"dataPoints":             encodeSumPoints(data.DataPoints),
			"aggregationTemporality": otlpTemporality(data.Temporality),
			"isMonotonic":            data.IsMonotonic,
		}
	case metricdata.Sum[float64]:
		out["sum"] = map[string]any{
			"dataPoints":             encodeSumFloatPoints(data.DataPoints),
			"aggregationTemporality": otlpTemporality(data.Temporality),
			"isMonotonic":            data.IsMonotonic,
		}
	case metricdata.Histogram[float64]:
		out["histogram"] = map[string]any{
			"dataPoints":             encodeHistogramPoints(data.DataPoints),
			"aggregationTemporality": otlpTemporality(data.Temporality),
		}
	default:
		return nil
	}
	return out
}

func encodeGaugePoints(points []metricdata.DataPoint[int64]) []map[string]any {
	out := make([]map[string]any, 0, len(points))
	for _, point := range points {
		item := encodePointBase(point.Attributes, point.StartTime, point.Time)
		item["asInt"] = strconv.FormatInt(point.Value, 10)
		out = append(out, item)
	}
	return out
}

func encodeGaugeFloatPoints(points []metricdata.DataPoint[float64]) []map[string]any {
	out := make([]map[string]any, 0, len(points))
	for _, point := range points {
		item := encodePointBase(point.Attributes, point.StartTime, point.Time)
		item["asDouble"] = point.Value
		out = append(out, item)
	}
	return out
}

func encodeSumPoints(points []metricdata.DataPoint[int64]) []map[string]any {
	return encodeGaugePoints(points)
}

func encodeSumFloatPoints(points []metricdata.DataPoint[float64]) []map[string]any {
	return encodeGaugeFloatPoints(points)
}

func encodeHistogramPoints(points []metricdata.HistogramDataPoint[float64]) []map[string]any {
	out := make([]map[string]any, 0, len(points))
	for _, point := range points {
		item := encodePointBase(point.Attributes, point.StartTime, point.Time)
		item["count"] = strconv.FormatUint(point.Count, 10)
		item["sum"] = point.Sum
		item["bucketCounts"] = encodeUint64Strings(point.BucketCounts)
		if len(point.Bounds) > 0 {
			item["explicitBounds"] = point.Bounds
		}
		if min, ok := point.Min.Value(); ok {
			item["min"] = min
		}
		if max, ok := point.Max.Value(); ok {
			item["max"] = max
		}
		out = append(out, item)
	}
	return out
}

func encodePointBase(attrs attribute.Set, start, at time.Time) map[string]any {
	item := make(map[string]any, 4)
	if encoded := encodeAttributes(attrs.ToSlice()); len(encoded) > 0 {
		item["attributes"] = encoded
	}
	if !at.IsZero() {
		item["timeUnixNano"] = strconv.FormatInt(at.UnixNano(), 10)
	}
	if !start.IsZero() {
		item["startTimeUnixNano"] = strconv.FormatInt(start.UnixNano(), 10)
	}
	return item
}

func encodeUint64Strings(values []uint64) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = strconv.FormatUint(value, 10)
	}
	return out
}

func encodeAttributes(attrs []attribute.KeyValue) []map[string]any {
	if len(attrs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(attrs))
	for _, kv := range attrs {
		value, ok := encodeAttributeValue(kv.Value)
		if !ok {
			continue
		}
		out = append(out, map[string]any{"key": string(kv.Key), "value": value})
	}
	return out
}

func encodeAttributeValue(value attribute.Value) (map[string]any, bool) {
	switch value.Type() {
	case attribute.BOOL:
		return map[string]any{"boolValue": value.AsBool()}, true
	case attribute.INT64:
		return map[string]any{"intValue": strconv.FormatInt(value.AsInt64(), 10)}, true
	case attribute.FLOAT64:
		return map[string]any{"doubleValue": value.AsFloat64()}, true
	case attribute.STRING:
		return map[string]any{"stringValue": value.AsString()}, true
	case attribute.BOOLSLICE, attribute.INT64SLICE, attribute.FLOAT64SLICE, attribute.STRINGSLICE:
		return map[string]any{"stringValue": value.Emit()}, true
	default:
		return nil, false
	}
}

// parseFloatEnv parses a float environment variable, reporting whether it was
// present and valid.
func parseFloatEnv(key string) (float64, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
