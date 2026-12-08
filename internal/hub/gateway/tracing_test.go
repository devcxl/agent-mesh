package gateway

import (
	"context"
	"net/http"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestSpanNameUsesMethodSegment(t *testing.T) {
	t.Parallel()

	if got := spanName("/hub.v1.HubControlService/AcquireWorktreeLease"); got != "hub.rpc.AcquireWorktreeLease" {
		t.Fatalf("spanName = %q", got)
	}
	if got := spanName(""); got != "hub.rpc" {
		t.Fatalf("spanName(empty) = %q", got)
	}
}

func TestExtractTraceContext(t *testing.T) {
	t.Parallel()

	header := http.Header{}
	header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")

	ctx := extractTraceContext(context.Background(), header)
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		t.Fatal("extracted span context is invalid")
	}
	if sc.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id = %s", sc.TraceID())
	}
	if sc.SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("span id = %s", sc.SpanID())
	}
	if !sc.IsRemote() || !sc.IsSampled() {
		t.Fatalf("span context must be remote and sampled: %+v", sc)
	}
}

func TestExtractTraceContextIgnoresInvalidHeader(t *testing.T) {
	t.Parallel()

	header := http.Header{}
	header.Set("traceparent", "not-a-traceparent")
	if sc := trace.SpanContextFromContext(extractTraceContext(context.Background(), header)); sc.IsValid() {
		t.Fatalf("invalid header produced valid span context: %+v", sc)
	}
}
