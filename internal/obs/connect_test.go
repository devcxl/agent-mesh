package obs_test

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

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/obs"
)

type headerCapturingHubHandler struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	mu      sync.Mutex
	headers map[string][]http.Header
}

func (h *headerCapturingHubHandler) record(method string, header http.Header) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.headers == nil {
		h.headers = map[string][]http.Header{}
	}
	h.headers[method] = append(h.headers[method], header.Clone())
}

func (h *headerCapturingHubHandler) captured(method string) []http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]http.Header(nil), h.headers[method]...)
}

func (h *headerCapturingHubHandler) PushMessageBlocks(_ context.Context, req *connect.Request[hubv1.PushMessageBlocksRequest]) (*connect.Response[hubv1.PushMessageBlocksResponse], error) {
	h.record("PushMessageBlocks", req.Header())
	return connect.NewResponse(&hubv1.PushMessageBlocksResponse{}), nil
}

func (h *headerCapturingHubHandler) StreamChat(_ context.Context, stream *connect.BidiStream[hubv1.StreamChatRequest, hubv1.StreamChatResponse]) error {
	h.record("StreamChat", stream.RequestHeader())
	if _, err := stream.Receive(); err != nil {
		return err
	}
	if err := stream.Send(&hubv1.StreamChatResponse{SessionId: "s1"}); err != nil {
		return err
	}
	return nil
}

func startCapturingHub(t *testing.T, handler hubv1connect.HubControlServiceHandler, opts ...connect.ClientOption) hubv1connect.HubControlServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	path, h := hubv1connect.NewHubControlServiceHandler(handler)
	mux.Handle(path, h)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return hubv1connect.NewHubControlServiceClient(srv.Client(), srv.URL, opts...)
}

func TestConnectClientInterceptorPropagatesUnaryAndStreaming(t *testing.T) {
	handler := &headerCapturingHubHandler{}

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	tracer := tp.Tracer("node-test")

	ctx, root := tracer.Start(context.Background(), "node.turn")
	defer root.End()

	unaryClient := startCapturingHub(t, handler, connect.WithInterceptors(obs.NewConnectClientInterceptor(tracer)))
	if _, err := unaryClient.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{})); err != nil {
		t.Fatalf("PushMessageBlocks: %v", err)
	}

	stream := unaryClient.StreamChat(ctx)
	if err := stream.Send(&hubv1.StreamChatRequest{SessionId: "s1"}); err != nil {
		t.Fatalf("stream.Send: %v", err)
	}
	if err := stream.CloseRequest(); err != nil {
		t.Fatalf("stream.CloseRequest: %v", err)
	}
	if _, err := stream.Receive(); err != nil {
		t.Fatalf("stream.Receive: %v", err)
	}
	_ = stream.CloseResponse()

	for _, method := range []string{"PushMessageBlocks", "StreamChat"} {
		headers := handler.captured(method)
		if len(headers) != 1 {
			t.Fatalf("%s captured %d headers, want 1", method, len(headers))
		}
		raw := headers[0].Get("traceparent")
		if !strings.HasPrefix(raw, "00-"+root.SpanContext().TraceID().String()+"-") {
			t.Fatalf("%s traceparent = %q, want trace id of root span %s", method, raw, root.SpanContext().TraceID())
		}
		carrier := http.Header{}
		carrier.Set("traceparent", raw)
		extracted := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), propagation.HeaderCarrier(carrier)))
		if !extracted.IsValid() || !extracted.IsRemote() || extracted.TraceID() != root.SpanContext().TraceID() {
			t.Fatalf("%s propagated span context invalid: %+v", method, extracted)
		}
		if extracted.SpanID() == root.SpanContext().SpanID() {
			t.Fatalf("%s propagated the parent span id instead of the client span id", method)
		}
	}

	// The client spans are children of the root span and share its trace.
	var clientSpans int
	for _, s := range exp.GetSpans() {
		if strings.HasPrefix(s.Name, "node.rpc.") {
			clientSpans++
			if s.SpanKind != trace.SpanKindClient {
				t.Fatalf("%s span kind = %v, want client", s.Name, s.SpanKind)
			}
			if s.Parent.SpanID() != root.SpanContext().SpanID() {
				t.Fatalf("%s parent span id = %s, want %s", s.Name, s.Parent.SpanID(), root.SpanContext().SpanID())
			}
			if s.SpanContext.TraceID() != root.SpanContext().TraceID() {
				t.Fatalf("%s trace id = %s, want %s", s.Name, s.SpanContext.TraceID(), root.SpanContext().TraceID())
			}
		}
	}
	if clientSpans != 2 {
		t.Fatalf("client spans = %d, want 2", clientSpans)
	}
}

func TestConnectClientInterceptorDoesNotFabricateTraceparent(t *testing.T) {
	handler := &headerCapturingHubHandler{}
	for _, tc := range []struct {
		name   string
		tracer trace.Tracer
	}{
		{name: "nil tracer", tracer: nil},
		{name: "noop tracer", tracer: trace.NewNoopTracerProvider().Tracer("noop")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := startCapturingHub(t, handler, connect.WithInterceptors(obs.NewConnectClientInterceptor(tc.tracer)))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := client.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{})); err != nil {
				t.Fatalf("PushMessageBlocks: %v", err)
			}
			headers := handler.captured("PushMessageBlocks")
			if len(headers) == 0 {
				t.Fatal("no request captured")
			}
			last := headers[len(headers)-1]
			if got := last.Values("traceparent"); len(got) != 0 {
				t.Fatalf("traceparent = %v, want absent when no span is active", got)
			}
			if got := last.Values("tracestate"); len(got) != 0 {
				t.Fatalf("tracestate = %v, want absent", got)
			}
		})
	}

	// A nil tracer still forwards a valid span that already exists in context.
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("parent").Start(context.Background(), "parent")
	defer span.End()
	client := startCapturingHub(t, handler, connect.WithInterceptors(obs.NewConnectClientInterceptor(nil)))
	if _, err := client.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{})); err != nil {
		t.Fatalf("PushMessageBlocks: %v", err)
	}
	headers := handler.captured("PushMessageBlocks")
	last := headers[len(headers)-1]
	if got := last.Get("traceparent"); !strings.Contains(got, span.SpanContext().TraceID().String()) {
		t.Fatalf("existing context span was not forwarded: %q", got)
	}
}

type spanView struct {
	TraceID      string
	SpanID       string
	ParentSpanID string
	Name         string
	Kind         int
}

func flattenOTLPSpans(t *testing.T, bodies []string) []spanView {
	t.Helper()
	var out []spanView
	for _, body := range bodies {
		var doc struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []struct {
						TraceID      string `json:"traceId"`
						SpanID       string `json:"spanId"`
						ParentSpanID string `json:"parentSpanId"`
						Name         string `json:"name"`
						Kind         int    `json:"kind"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatalf("decode OTLP body: %v", err)
		}
		for _, rs := range doc.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					out = append(out, spanView{
						TraceID: sp.TraceID, SpanID: sp.SpanID, ParentSpanID: sp.ParentSpanID,
						Name: sp.Name, Kind: sp.Kind,
					})
				}
			}
		}
	}
	return out
}

func TestConnectClientOTLPExporterParentChildChain(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []string
	)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/traces" {
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")

	ctx := context.Background()
	nodeProvider, warnings, err := obs.NewFromEnv(ctx, obs.Config{ServiceName: "agent-node"})
	if err != nil {
		t.Fatalf("node provider: %v", err)
	}
	if len(warnings) > 0 {
		t.Fatalf("node provider warnings: %v", warnings)
	}
	hubProvider, warnings, err := obs.NewFromEnv(ctx, obs.Config{ServiceName: "agent-hub"})
	if err != nil {
		t.Fatalf("hub provider: %v", err)
	}
	if len(warnings) > 0 {
		t.Fatalf("hub provider warnings: %v", warnings)
	}

	handler := &headerCapturingHubHandler{}
	mux := http.NewServeMux()
	path, h := hubv1connect.NewHubControlServiceHandler(handler,
		connect.WithInterceptors(gateway.NewTracingInterceptor(hubProvider.Tracer("hub-server"))))
	mux.Handle(path, h)
	hub := httptest.NewUnstartedServer(mux)
	hub.EnableHTTP2 = true
	hub.StartTLS()
	defer hub.Close()

	client := hubv1connect.NewHubControlServiceClient(hub.Client(), hub.URL,
		connect.WithInterceptors(obs.NewConnectClientInterceptor(nodeProvider.Tracer("node-client"))))

	if _, err := client.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{})); err != nil {
		t.Fatalf("PushMessageBlocks: %v", err)
	}
	stream := client.StreamChat(ctx)
	if err := stream.Send(&hubv1.StreamChatRequest{SessionId: "s1"}); err != nil {
		t.Fatalf("stream.Send: %v", err)
	}
	if err := stream.CloseRequest(); err != nil {
		t.Fatalf("stream.CloseRequest: %v", err)
	}
	if _, err := stream.Receive(); err != nil {
		t.Fatalf("stream.Receive: %v", err)
	}
	_ = stream.CloseResponse()

	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nodeProvider.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("node shutdown: %v", err)
	}
	if err := hubProvider.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("hub shutdown: %v", err)
	}

	mu.Lock()
	captured := append([]string(nil), bodies...)
	mu.Unlock()
	if len(captured) == 0 {
		t.Fatal("OTLP receiver saw no /v1/traces requests")
	}
	spans := flattenOTLPSpans(t, captured)

	for _, method := range []string{"PushMessageBlocks", "StreamChat"} {
		clientName := "node.rpc." + method
		serverName := "hub.rpc." + method
		var clientSpan, serverSpan *spanView
		for i := range spans {
			switch spans[i].Name {
			case clientName:
				clientSpan = &spans[i]
			case serverName:
				serverSpan = &spans[i]
			}
		}
		if clientSpan == nil || serverSpan == nil {
			t.Fatalf("%s: missing spans; client=%+v server=%+v all=%+v", method, clientSpan, serverSpan, spans)
		}
		if clientSpan.Kind != 3 { // SPAN_KIND_CLIENT
			t.Fatalf("%s client span kind = %d, want 3", method, clientSpan.Kind)
		}
		if serverSpan.Kind != 2 { // SPAN_KIND_SERVER
			t.Fatalf("%s server span kind = %d, want 2", method, serverSpan.Kind)
		}
		if serverSpan.TraceID != clientSpan.TraceID {
			t.Fatalf("%s trace ids differ: client=%s server=%s", method, clientSpan.TraceID, serverSpan.TraceID)
		}
		if serverSpan.ParentSpanID != clientSpan.SpanID {
			t.Fatalf("%s server parent = %s, want client span %s", method, serverSpan.ParentSpanID, clientSpan.SpanID)
		}
	}
}
