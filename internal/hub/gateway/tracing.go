package gateway

import (
	"context"
	"strings"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// tracingInterceptor starts a server span for every ConnectRPC unary and
// streaming handler and extracts a W3C traceparent header when present. It is a
// manual, dependency-free alternative to contrib instrumentation.
type tracingInterceptor struct {
	tracer trace.Tracer
}

// NewTracingInterceptor builds a Connect interceptor that records one span per
// RPC entry. A nil tracer disables it.
func NewTracingInterceptor(tracer trace.Tracer) connect.Interceptor {
	return &tracingInterceptor{tracer: tracer}
}

func (i *tracingInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if i.tracer == nil {
			return next(ctx, req)
		}
		ctx = extractTraceContext(ctx, req.Header())
		ctx, span := i.tracer.Start(ctx, spanName(req.Spec().Procedure),
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(rpcAttributes(req.Spec())...),
		)
		defer span.End()

		resp, err := next(ctx, req)
		finishSpan(span, err)
		return resp, err
	}
}

func (i *tracingInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i *tracingInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if i.tracer == nil {
			return next(ctx, conn)
		}
		ctx = extractTraceContext(ctx, conn.RequestHeader())
		ctx, span := i.tracer.Start(ctx, spanName(conn.Spec().Procedure),
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(rpcAttributes(conn.Spec())...),
		)
		defer span.End()

		err := next(ctx, conn)
		finishSpan(span, err)
		return err
	}
}

func finishSpan(span trace.Span, err error) {
	if err == nil {
		span.SetStatus(codes.Ok, "")
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func rpcAttributes(spec connect.Spec) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("rpc.system", "connect"),
		attribute.String("rpc.method", spec.Procedure),
		attribute.String("rpc.connect.stream_type", spec.StreamType.String()),
	}
}

// spanName keeps span names low-cardinality: the last path segment of a Connect
// procedure (e.g. "AcquireWorktreeLease").
func spanName(procedure string) string {
	name := strings.TrimPrefix(procedure, "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	if name == "" {
		return "hub.rpc"
	}
	return "hub.rpc." + name
}

// extractTraceContext parses the W3C traceparent header into a remote parent
// span context. Invalid headers are ignored.
func extractTraceContext(ctx context.Context, header interface{ Get(string) string }) context.Context {
	if header == nil {
		return ctx
	}
	raw := strings.TrimSpace(header.Get("traceparent"))
	if raw == "" {
		return ctx
	}
	parts := strings.Split(raw, "-")
	if len(parts) < 4 {
		return ctx
	}
	// W3C trace-context: version ff is reserved/invalid and must never be
	// accepted, even though its field layout matches a future version.
	if parts[0] == "ff" {
		return ctx
	}
	traceID, err := trace.TraceIDFromHex(parts[1])
	if err != nil {
		return ctx
	}
	spanID, err := trace.SpanIDFromHex(parts[2])
	if err != nil {
		return ctx
	}
	flags := trace.FlagsSampled
	if parts[3] == "00" {
		flags = 0
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: flags,
		Remote:     true,
	})
	if !sc.IsValid() {
		return ctx
	}
	return trace.ContextWithRemoteSpanContext(ctx, sc)
}
