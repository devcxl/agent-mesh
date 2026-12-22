package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/obs"
)

type traceHeaderHubHandler struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	mu      sync.Mutex
	headers map[string]http.Header
}

func (h *traceHeaderHubHandler) record(method string, header http.Header) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.headers == nil {
		h.headers = map[string]http.Header{}
	}
	h.headers[method] = header.Clone()
}

func (h *traceHeaderHubHandler) PushMessageBlocks(_ context.Context, req *connect.Request[hubv1.PushMessageBlocksRequest]) (*connect.Response[hubv1.PushMessageBlocksResponse], error) {
	h.record("PushMessageBlocks", req.Header())
	return connect.NewResponse(&hubv1.PushMessageBlocksResponse{}), nil
}

func (h *traceHeaderHubHandler) StreamChat(_ context.Context, stream *connect.BidiStream[hubv1.StreamChatRequest, hubv1.StreamChatResponse]) error {
	h.record("StreamChat", stream.RequestHeader())
	if _, err := stream.Receive(); err != nil {
		return err
	}
	return stream.Send(&hubv1.StreamChatResponse{SessionId: "s1"})
}

func TestHubClientFactoryInjectsTraceparentOnUnaryAndStreamClients(t *testing.T) {
	handler := &traceHeaderHubHandler{}
	mux := http.NewServeMux()
	path, h := hubv1connect.NewHubControlServiceHandler(handler)
	mux.Handle(path, h)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tp := sdktrace.NewTracerProvider()
	ctx, root := tp.Tracer("node-test").Start(context.Background(), "node.turn")
	defer root.End()

	factory := &hubClientFactory{
		hubURL:       srv.URL,
		httpClient:   srv.Client(),
		streamClient: srv.Client(),
		token:        "token",
		tracing:      obs.NewConnectClientInterceptor(tp.Tracer("node-connect")),
	}
	clients := factory.For("11111111-1111-1111-1111-111111111111")

	if _, err := clients.hub.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{})); err != nil {
		t.Fatalf("PushMessageBlocks: %v", err)
	}
	stream := clients.stream.StreamChat(ctx)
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

	handler.mu.Lock()
	defer handler.mu.Unlock()
	for _, method := range []string{"PushMessageBlocks", "StreamChat"} {
		header, ok := handler.headers[method]
		if !ok {
			t.Fatalf("%s header not captured", method)
		}
		if got := header.Get("X-Workspace-Id"); got != "11111111-1111-1111-1111-111111111111" {
			t.Fatalf("%s workspace header = %q", method, got)
		}
		raw := header.Get("traceparent")
		if !strings.HasPrefix(raw, "00-"+root.SpanContext().TraceID().String()+"-") {
			t.Fatalf("%s traceparent = %q, want trace id %s", method, raw, root.SpanContext().TraceID())
		}
	}
}
