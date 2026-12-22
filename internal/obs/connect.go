package obs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var connectTracePropagator = propagation.TraceContext{}

// NewConnectClientInterceptor records one client span per outbound Connect RPC
// and injects the W3C trace context (traceparent/tracestate) into the request
// headers. A nil tracer still propagates an existing valid span context from
// the call's context, but never fabricates headers when no span is active.
func NewConnectClientInterceptor(tracer trace.Tracer) connect.Interceptor {
	return &connectClientTraceInterceptor{tracer: tracer}
}

type connectClientTraceInterceptor struct {
	tracer trace.Tracer
}

func (i *connectClientTraceInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, span := i.startSpan(ctx, req.Spec())
		if span != nil {
			defer span.End()
		}
		injectConnectTraceContext(ctx, req.Header())

		resp, err := next(ctx, req)
		if span != nil {
			finishConnectClientSpan(span, err)
		}
		return resp, err
	}
}

func (i *connectClientTraceInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		ctx, span := i.startSpan(ctx, spec)
		conn := next(ctx, spec)
		// Request headers are written on the first Send, so mutating the header
		// map here (before the caller can send) is still in time.
		injectConnectTraceContext(ctx, conn.RequestHeader())
		if span == nil {
			return conn
		}
		return &streamingClientTraceConn{StreamingClientConn: conn, span: span}
	}
}

func (i *connectClientTraceInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func (i *connectClientTraceInterceptor) startSpan(ctx context.Context, spec connect.Spec) (context.Context, trace.Span) {
	if i == nil || i.tracer == nil {
		return ctx, nil
	}
	return i.tracer.Start(ctx, connectClientSpanName(spec.Procedure),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("rpc.system", "connect"),
			attribute.String("rpc.method", spec.Procedure),
			attribute.String("rpc.connect.stream_type", spec.StreamType.String()),
		),
	)
}

func connectClientSpanName(procedure string) string {
	name := strings.TrimPrefix(procedure, "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	if name == "" {
		return "node.rpc"
	}
	return "node.rpc." + name
}

// injectConnectTraceContext writes traceparent/tracestate only when ctx holds a
// valid span context; otherwise the request headers are left untouched.
func injectConnectTraceContext(ctx context.Context, header http.Header) {
	if header == nil {
		return
	}
	if sc := trace.SpanContextFromContext(ctx); !sc.IsValid() {
		return
	}
	connectTracePropagator.Inject(ctx, propagation.HeaderCarrier(header))
}

func finishConnectClientSpan(span trace.Span, err error) {
	if err == nil || errors.Is(err, io.EOF) {
		span.SetStatus(codes.Ok, "")
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

type streamingClientTraceConn struct {
	connect.StreamingClientConn
	span trace.Span
	once sync.Once
}

func (c *streamingClientTraceConn) finish(err error) {
	c.once.Do(func() {
		finishConnectClientSpan(c.span, err)
		c.span.End()
	})
}

func (c *streamingClientTraceConn) Send(msg any) error {
	err := c.StreamingClientConn.Send(msg)
	if err != nil {
		c.finish(err)
	}
	return err
}

func (c *streamingClientTraceConn) Receive(msg any) error {
	err := c.StreamingClientConn.Receive(msg)
	if err != nil {
		c.finish(err)
	}
	return err
}

func (c *streamingClientTraceConn) CloseRequest() error {
	err := c.StreamingClientConn.CloseRequest()
	if err != nil {
		c.finish(err)
	}
	return err
}

func (c *streamingClientTraceConn) CloseResponse() error {
	err := c.StreamingClientConn.CloseResponse()
	c.finish(err)
	return err
}
