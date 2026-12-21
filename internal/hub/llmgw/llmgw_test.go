package llmgw_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/llmgw"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type stubSecretDecryptor struct {
	mu      sync.Mutex
	secrets map[uuid.UUID][]byte
	calls   int
}

func (s *stubSecretDecryptor) DecryptSecretSystem(_ context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	pt, ok := s.secrets[secretID]
	if !ok {
		return nil, vault.ErrSecretNotFound
	}
	cp := make([]byte, len(pt))
	copy(cp, pt)
	return &vault.DecryptedSecret{
		Metadata: vault.SecretMetadata{
			ID:         secretID,
			Name:       "test-secret",
			SecretType: "api_key",
		},
		Plaintext: cp,
	}, nil
}

type memoryStore struct {
	mu           sync.Mutex
	preflightFn  func(context.Context, db.Scope, llmgw.PreflightParams) (*llmgw.PreflightResult, error)
	settleFn     func(context.Context, *db.Scope, llmgw.SettleMessageInput) (*llmgw.SettlementResult, error)
	settlements  []llmgw.SettleMessageInput
	sessionSpent protocol.USDAmount
}

func (m *memoryStore) PreflightAndCreateMessage(ctx context.Context, scope db.Scope, params llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
	if m.preflightFn != nil {
		return m.preflightFn(ctx, scope, params)
	}
	return nil, llmgw.ErrSessionNotFound
}

func (m *memoryStore) ResolveDeviceEndpoint(context.Context, uuid.UUID) (string, *uuid.UUID, error) {
	return "", nil, llmgw.ErrEndpointUnavailable
}

func (m *memoryStore) SettleMessage(ctx context.Context, scope *db.Scope, input llmgw.SettleMessageInput) (*llmgw.SettlementResult, error) {
	m.mu.Lock()
	m.settlements = append(m.settlements, input)
	m.sessionSpent += input.CostUSD
	spent := m.sessionSpent
	m.mu.Unlock()

	if m.settleFn != nil {
		return m.settleFn(ctx, scope, input)
	}
	return &llmgw.SettlementResult{
		MessageID:       input.MessageID,
		Settled:         true,
		Applied:         true,
		CostUSD:         input.CostUSD,
		SessionSpentUSD: spent,
		Reason:          "settled",
		Usage:           input.Usage,
	}, nil
}

// controlImpl exposes llmgw.Service.StreamChat through the generated HubControlService
// handler while inheriting Unimplemented stubs for every other RPC.
type controlImpl struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	svc *llmgw.Service
}

// StreamChat delegates the bidi chat stream to the service under test.
func (c *controlImpl) StreamChat(ctx context.Context, stream *connect.BidiStream[hubv1.StreamChatRequest, hubv1.StreamChatResponse]) error {
	return c.svc.StreamChat(ctx, stream)
}

func TestBillingFixedPointAndAbortedEstimation(t *testing.T) {
	pricing := modelcatalog.ModelPricingMicros{
		InputUSD:      3_000_000,  // $3.000000 / 1M
		OutputUSD:     15_000_000, // $15.000000 / 1M
		CacheReadUSD:  300_000,    // $0.300000 / 1M
		CacheWriteUSD: 3_750_000,  // $3.750000 / 1M
	}

	cost, err := llmgw.ComputeMessageCost(pricing, chat.TokenUsage{
		InputTokens:      1234,
		OutputTokens:     567,
		CacheReadTokens:  890,
		CacheWriteTokens: 100,
	})
	if err != nil {
		t.Fatalf("ComputeMessageCost: %v", err)
	}
	// 1234*3 + 567*15 + 890*0.3 + 100*3.75 = 3702 + 8505 + 267 + 375 = 12849 micro-dollars = $0.012849
	if cost.String() != "0.012849" {
		t.Fatalf("cost = %s, want 0.012849", cost.String())
	}

	if _, err := llmgw.ComputeMessageCost(pricing, chat.TokenUsage{InputTokens: -1}); !errors.Is(err, llmgw.ErrInvalidCostAmount) {
		t.Fatalf("expected ErrInvalidCostAmount for negative tokens, got %v", err)
	}

	// Aborted stream estimation when provider gave no usage frame.
	est := llmgw.EstimateAbortedUsage(
		chat.ChatRequest{
			SystemPrompt: "12345678", // 8 chars -> 2 tokens
			Messages: []chat.ChatMessage{{
				Role:   "user",
				Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "12345"}}, // 5 chars -> 2 tokens
			}},
		},
		"hello world!", // 12 chars
		"reason",       // 6 chars -> total 18 chars -> (18+3)/4 = 5 tokens
		"",
		nil,
	)
	if !est.Estimated || est.InputTokens != 4 || est.OutputTokens != 5 {
		t.Fatalf("unexpected aborted estimation: %+v", est)
	}
}

func TestRedactionBeforeCloudEgressAndOllamaOption(t *testing.T) {
	var capturedBody string
	var capturedAPIKey string
	var capturedSessionHeader string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAPIKey = r.Header.Get("x-api-key")
		capturedSessionHeader = r.Header.Get("X-Session-Id")
		b, _ := io.ReadAll(r.Body)
		capturedBody = string(b)

		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Safe response\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
		}
	}))
	defer upstream.Close()

	secID := uuid.New()
	hubOnlyAPIKey := "sk-ant-api03-hub-only-secret-9999999999"
	secrets := &stubSecretDecryptor{
		secrets: map[uuid.UUID][]byte{secID: []byte(hubOnlyAPIKey)},
	}

	wsID := uuid.New()
	userID := uuid.New()
	sessID := uuid.New()
	msgID := uuid.New()
	modelID := uuid.New()
	provID := uuid.New()

	store := &memoryStore{
		preflightFn: func(_ context.Context, scope db.Scope, p llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
			return &llmgw.PreflightResult{
				SessionID:      p.SessionID,
				WorkspaceID:    wsID,
				MessageID:      p.MessageID,
				EffectiveScope: scope,
				Candidates: []llmgw.ModelCandidate{{
					ModelID:      modelID,
					ProviderID:   provID,
					ModelCode:    "claude-sonnet-4-5",
					ProviderName: "anthropic-cloud",
					ProviderType: "anthropic",
					BaseURL:      &upstream.URL,
					SecretID:     &secID,
					Pricing:      modelcatalog.ModelPricingMicros{InputUSD: 3_000_000, OutputUSD: 15_000_000},
				}},
			}, nil
		},
	}

	svc, err := llmgw.NewService(
		nil,
		secrets,
		llmgw.WithStore(store),
		llmgw.WithScopeExtractor(func(ctx context.Context) (db.Scope, bool) {
			return db.Scope{UserID: &userID, WorkspaceID: &wsID}, true
		}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Mount ConnectRPC HubControlService handler to test full BidiStream StreamChat.
	path, handler := hubv1connect.NewHubControlServiceHandler(&controlImpl{svc: svc})
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	rpcSrv := httptest.NewUnstartedServer(mux)
	rpcSrv.EnableHTTP2 = true
	rpcSrv.StartTLS()
	defer rpcSrv.Close()

	client := hubv1connect.NewHubControlServiceClient(rpcSrv.Client(), rpcSrv.URL, connect.WithGRPC())
	stream := client.StreamChat(context.Background())

	rawSecretInPrompt := "ghp_1234567890abcdefghijklmnop"
	rawAWSKey := "AKIAIOSFODNN7EXAMPLE"
	if err := stream.Send(&hubv1.StreamChatRequest{
		SessionId:    sessID.String(),
		MessageId:    msgID.String(),
		ModelId:      modelID.String(),
		SystemPrompt: "System leaked " + rawAWSKey,
		Messages: []*hubv1.ChatMessage{{
			Role: hubv1.MessageRole_MESSAGE_ROLE_USER,
			Blocks: []*hubv1.ChatMessageBlock{{
				BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT,
				Text:      "My token is " + rawSecretInPrompt,
			}},
		}},
	}); err != nil {
		t.Fatalf("stream.Send: %v", err)
	}
	if err := stream.CloseRequest(); err != nil {
		t.Fatalf("CloseRequest: %v", err)
	}

	var gotText string
	var gotCompleted *hubv1.ChatCompleted
	for {
		resp, recvErr := stream.Receive()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			t.Fatalf("stream.Receive: %v", recvErr)
		}
		rawResp, _ := json.Marshal(resp)
		if strings.Contains(string(rawResp), hubOnlyAPIKey) {
			t.Fatalf("StreamChatResponse leaked Hub API key!")
		}
		switch ev := resp.Event.(type) {
		case *hubv1.StreamChatResponse_TextDelta:
			gotText += ev.TextDelta.GetText()
		case *hubv1.StreamChatResponse_Completed:
			gotCompleted = ev.Completed
		}
	}

	if capturedAPIKey != hubOnlyAPIKey {
		t.Fatalf("upstream x-api-key = %q, want %q", capturedAPIKey, hubOnlyAPIKey)
	}
	if capturedSessionHeader != sessID.String() {
		t.Fatalf("upstream X-Session-Id = %q, want %q", capturedSessionHeader, sessID.String())
	}
	if strings.Contains(capturedBody, rawSecretInPrompt) || strings.Contains(capturedBody, rawAWSKey) {
		t.Fatalf("raw secret leaked to cloud LLM egress: %s", capturedBody)
	}
	if !strings.Contains(capturedBody, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in cloud outbound body: %s", capturedBody)
	}
	if gotText != "Safe response" || gotCompleted == nil || !gotCompleted.GetSettled() {
		t.Fatalf("unexpected response: text=%q completed=%+v", gotText, gotCompleted)
	}
	if gotCompleted.GetCostUsd() != "0.000090" {
		t.Fatalf("cost_usd = %q, want 0.000090", gotCompleted.GetCostUsd())
	}

	// Verify internal Ollama redaction toggle.
	svcSkipOllama, err := llmgw.NewService(nil, secrets, llmgw.WithStore(store), llmgw.WithAllowUnredactedInternalOllama(true))
	if err != nil {
		t.Fatalf("NewService ollama: %v", err)
	}
	baseReq := chat.ChatRequest{
		SystemPrompt: "token=" + rawSecretInPrompt,
		Messages: []chat.ChatMessage{{
			Role:   "user",
			Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: rawAWSKey}},
		}},
	}
	ollamaOut := svcSkipOllama.PrepareOutboundRequest(baseReq, "ollama", "qwen3:32b")
	if !strings.Contains(ollamaOut.SystemPrompt, rawSecretInPrompt) || !strings.Contains(ollamaOut.Messages[0].Blocks[0].Text, rawAWSKey) {
		t.Fatalf("expected internal ollama to skip redaction when configured")
	}
	cloudOut := svcSkipOllama.PrepareOutboundRequest(baseReq, "anthropic", "claude-sonnet-4-5")
	if strings.Contains(cloudOut.SystemPrompt, rawSecretInPrompt) || strings.Contains(cloudOut.Messages[0].Blocks[0].Text, rawAWSKey) {
		t.Fatalf("expected cloud provider to always redact even when ollama skip is enabled")
	}
}

func TestCircuitBreakerRetryAndFallback(t *testing.T) {
	t.Run("circuit breaker state machine", func(t *testing.T) {
		now := time.Unix(1000, 0)
		cb := llmgw.NewCircuitBreakerRegistry(llmgw.CircuitConfig{
			FailureThreshold: 2,
			OpenTimeout:      10 * time.Second,
			Now:              func() time.Time { return now },
		})
		pid := uuid.New()

		if !cb.Allow(pid) || cb.State(pid) != llmgw.CircuitClosed {
			t.Fatalf("expected initial closed state")
		}
		cb.RecordFailure(pid)
		if cb.State(pid) != llmgw.CircuitClosed || !cb.Allow(pid) {
			t.Fatalf("expected closed after 1 failure")
		}
		cb.RecordFailure(pid)
		if cb.State(pid) != llmgw.CircuitOpen || cb.Allow(pid) {
			t.Fatalf("expected open after 2 failures")
		}

		now = now.Add(11 * time.Second)
		if cb.State(pid) != llmgw.CircuitHalfOpen || !cb.Allow(pid) {
			t.Fatalf("expected half-open probe admitted after cooldown")
		}
		if cb.Allow(pid) {
			t.Fatalf("expected second concurrent half-open probe to be rejected")
		}
		cb.RecordFailure(pid)
		if cb.State(pid) != llmgw.CircuitOpen || cb.Allow(pid) {
			t.Fatalf("expected immediate re-open on half-open probe failure")
		}

		now = now.Add(11 * time.Second)
		if !cb.Allow(pid) {
			t.Fatalf("expected half-open probe after second cooldown")
		}
		cb.RecordSuccess(pid)
		if cb.State(pid) != llmgw.CircuitClosed || !cb.Allow(pid) {
			t.Fatalf("expected closed after half-open success")
		}
	})

	t.Run("429 backoff retry and 5xx circuit open with capability-matched fallback", func(t *testing.T) {
		var primaryHits atomic.Int32
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit := primaryHits.Add(1)
			if hit == 1 {
				// First call: 429 then 200 on second attempt.
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"try again"}}`))
				return
			}
			if hit == 2 {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"from-primary\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				return
			}
			// Subsequent calls always 503 to trip circuit breaker.
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"overloaded"}}`))
		}))
		defer primarySrv.Close()

		var incompatibleHits atomic.Int32
		incompatibleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			incompatibleHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer incompatibleSrv.Close()

		var fallbackHits atomic.Int32
		fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fallbackHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"from-fallback\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}))
		defer fallbackSrv.Close()

		wsID := uuid.New()
		userID := uuid.New()
		sessID := uuid.New()

		primProvID := uuid.New()
		primModelID := uuid.New()
		incompProvID := uuid.New()
		incompModelID := uuid.New()
		fbProvID := uuid.New()
		fbModelID := uuid.New()

		primary := llmgw.ModelCandidate{
			ModelID:          primModelID,
			ProviderID:       primProvID,
			ModelCode:        "primary-model",
			ProviderName:     "primary",
			ProviderType:     "openai_compatible",
			BaseURL:          &primarySrv.URL,
			CapabilitiesJSON: []byte(`{"tools":true,"reasoning":true}`),
			Pricing:          modelcatalog.ModelPricingMicros{InputUSD: 1_000_000, OutputUSD: 2_000_000},
		}
		allEnabled := []llmgw.ModelCandidate{
			primary,
			{
				ModelID:          incompModelID,
				ProviderID:       incompProvID,
				ModelCode:        "no-tools-model",
				ProviderName:     "incompatible",
				ProviderType:     "openai_compatible",
				BaseURL:          &incompatibleSrv.URL,
				CapabilitiesJSON: []byte(`{"tools":false,"reasoning":true}`),
			},
			{
				ModelID:          fbModelID,
				ProviderID:       fbProvID,
				ModelCode:        "fallback-model",
				ProviderName:     "fallback",
				ProviderType:     "openai_compatible",
				BaseURL:          &fallbackSrv.URL,
				CapabilitiesJSON: []byte(`{"tools":true,"reasoning":true}`),
				Pricing:          modelcatalog.ModelPricingMicros{InputUSD: 2_000_000, OutputUSD: 4_000_000},
			},
		}

		store := &memoryStore{
			preflightFn: func(_ context.Context, scope db.Scope, p llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
				chain := llmgw.SelectCandidateChain(&primary, allEnabled, p.RequiredCaps)
				return &llmgw.PreflightResult{
					SessionID:      p.SessionID,
					WorkspaceID:    wsID,
					MessageID:      p.MessageID,
					EffectiveScope: scope,
					Candidates:     chain,
				}, nil
			},
		}

		cb := llmgw.NewCircuitBreakerRegistry(llmgw.CircuitConfig{
			FailureThreshold: 1,
			OpenTimeout:      1 * time.Minute,
		})
		svc, err := llmgw.NewService(
			nil,
			nil,
			llmgw.WithStore(store),
			llmgw.WithCircuitBreaker(cb),
			llmgw.WithRetryConfig(llmgw.RetryConfig{
				MaxAttempts: 2,
				BaseDelay:   1 * time.Millisecond,
				MaxDelay:    5 * time.Millisecond,
				Sleep:       func(context.Context, time.Duration) error { return nil },
			}),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
		req := &hubv1.StreamChatRequest{
			SessionId:      sessID.String(),
			EnableThinking: true,
			Tools:          []*hubv1.ChatToolDefinition{{Name: "bash", Description: "run"}},
		}

		// Turn 1: 429 retry succeeds on primary.
		var text1 string
		if err := svc.ExecuteTurn(context.Background(), scope, req, func(r *hubv1.StreamChatResponse) error {
			if td := r.GetTextDelta(); td != nil {
				text1 += td.GetText()
			}
			return nil
		}); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		if text1 != "from-primary" || primaryHits.Load() != 2 {
			t.Fatalf("turn 1 text=%q primaryHits=%d", text1, primaryHits.Load())
		}

		// Turn 2: primary returns 503 twice -> opens circuit & falls back to capability-matched fallback (skipping incompatible).
		var text2 string
		if err := svc.ExecuteTurn(context.Background(), scope, req, func(r *hubv1.StreamChatResponse) error {
			if td := r.GetTextDelta(); td != nil {
				text2 += td.GetText()
			}
			return nil
		}); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		if text2 != "from-fallback" {
			t.Fatalf("turn 2 text=%q, want from-fallback", text2)
		}
		if incompatibleHits.Load() != 0 {
			t.Fatalf("incompatible model without tools capability should not have been called, hits=%d", incompatibleHits.Load())
		}
		if cb.State(primProvID) != llmgw.CircuitOpen {
			t.Fatalf("expected primary circuit breaker open, got %s", cb.State(primProvID))
		}

		// Turn 3: circuit breaker already open -> primary skipped completely (hits remain 4), goes straight to fallback.
		hitsBefore := primaryHits.Load()
		var text3 string
		if err := svc.ExecuteTurn(context.Background(), scope, req, func(r *hubv1.StreamChatResponse) error {
			if td := r.GetTextDelta(); td != nil {
				text3 += td.GetText()
			}
			return nil
		}); err != nil {
			t.Fatalf("turn 3 failed: %v", err)
		}
		if primaryHits.Load() != hitsBefore || text3 != "from-fallback" || fallbackHits.Load() != 2 {
			t.Fatalf("expected immediate circuit skip of primary: hitsBefore=%d after=%d fbHits=%d text=%q",
				hitsBefore, primaryHits.Load(), fallbackHits.Load(), text3)
		}
	})
}

func TestMidStreamCancelAbortsAndEstimatesCost(t *testing.T) {
	firstSent := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Partial answer text\"}}]}\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(firstSent)
		<-r.Context().Done()
	}))
	defer srv.Close()

	wsID := uuid.New()
	userID := uuid.New()
	sessID := uuid.New()
	msgID := uuid.New()
	modelID := uuid.New()
	provID := uuid.New()

	store := &memoryStore{
		preflightFn: func(_ context.Context, scope db.Scope, p llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
			return &llmgw.PreflightResult{
				SessionID:      p.SessionID,
				WorkspaceID:    wsID,
				MessageID:      p.MessageID,
				EffectiveScope: scope,
				Candidates: []llmgw.ModelCandidate{{
					ModelID:      modelID,
					ProviderID:   provID,
					ModelCode:    "gpt-4o",
					ProviderName: "oai",
					ProviderType: "openai_compatible",
					BaseURL:      &srv.URL,
					Pricing:      modelcatalog.ModelPricingMicros{InputUSD: 1_000_000, OutputUSD: 10_000_000},
				}},
			}, nil
		},
	}

	svc, err := llmgw.NewService(
		nil,
		nil,
		llmgw.WithStore(store),
		llmgw.WithScopeExtractor(func(ctx context.Context) (db.Scope, bool) {
			return db.Scope{UserID: &userID, WorkspaceID: &wsID}, true
		}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	path, handler := hubv1connect.NewHubControlServiceHandler(&controlImpl{svc: svc})
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	rpcSrv := httptest.NewUnstartedServer(mux)
	rpcSrv.EnableHTTP2 = true
	rpcSrv.StartTLS()
	defer rpcSrv.Close()

	client := hubv1connect.NewHubControlServiceClient(rpcSrv.Client(), rpcSrv.URL, connect.WithGRPC())
	stream := client.StreamChat(context.Background())

	if err := stream.Send(&hubv1.StreamChatRequest{
		SessionId: sessID.String(),
		MessageId: msgID.String(),
		Messages: []*hubv1.ChatMessage{{
			Role:   hubv1.MessageRole_MESSAGE_ROLE_USER,
			Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "Explain everything"}},
		}},
	}); err != nil {
		t.Fatalf("initial Send: %v", err)
	}

	<-firstSent
	resp, err := stream.Receive()
	if err != nil {
		t.Fatalf("first Receive: %v", err)
	}
	if resp.GetTextDelta().GetText() != "Partial answer text" {
		t.Fatalf("unexpected first delta: %+v", resp)
	}

	// Send mid-stream cancel.
	if err := stream.Send(&hubv1.StreamChatRequest{
		SessionId: sessID.String(),
		MessageId: msgID.String(),
		Cancel:    true,
	}); err != nil {
		t.Fatalf("cancel Send: %v", err)
	}
	_ = stream.CloseRequest()

	var sawUsage *hubv1.ChatUsage
	for {
		r, rErr := stream.Receive()
		if rErr != nil {
			if connect.CodeOf(rErr) != connect.CodeCanceled && !errors.Is(rErr, io.EOF) {
				t.Fatalf("expected CodeCanceled or EOF after abort, got %v", rErr)
			}
			break
		}
		if u := r.GetUsage(); u != nil {
			sawUsage = u
		}
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.settlements) != 1 {
		t.Fatalf("expected 1 aborted settlement, got %d", len(store.settlements))
	}
	s := store.settlements[0]
	if s.Status != "aborted" || !s.Usage.Estimated || s.Usage.OutputTokens <= 0 || s.CostUSD <= 0 {
		t.Fatalf("unexpected aborted settlement: %+v", s)
	}
	if sawUsage == nil || sawUsage.GetCostUsd() != s.CostUSD.String() {
		t.Fatalf("expected client to receive aborted ChatUsage %s, got %+v", s.CostUSD.String(), sawUsage)
	}
}

func TestLLMGWPostgresRLSAndBillingIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	// This test stores a real vault secret (random throwaway KEK, version "v1"). Hold the
	// global secrets lock for its lifetime so a concurrent vault KEK rotation cannot try to
	// re-encrypt it and abort with a GCM authentication failure.
	db.LockSecretsGlobal(t, sysPool)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Upstream mock Anthropic SSE server.
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("x-api-key") != "sk-ant-integration-secret-xyz" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1000,\"cache_read_input_tokens\":0,\"cache_creation_input_tokens\":0,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"DB integrated reply\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":500}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
		}
	}))
	defer upstream.Close()

	kek := make([]byte, vault.KEKSize)
	if _, err := rand.Read(kek); err != nil {
		t.Fatalf("rand KEK: %v", err)
	}
	kr, err := vault.NewKeyring("v1", kek)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	vaultSvc, err := vault.NewService(appPool, kr)
	if err != nil {
		t.Fatalf("vault.NewService: %v", err)
	}

	aliceID := uuid.New()
	bobID := uuid.New()
	carolID := uuid.New()
	wsAID := uuid.New()
	wsBID := uuid.New()
	devID := uuid.New()
	wtAID := uuid.New()
	provID := uuid.New()
	modelID := uuid.New()
	agentAID := uuid.New()
	agentBID := uuid.New()
	sessAID := uuid.New()
	sessBID := uuid.New()

	secMeta, err := vaultSvc.EncryptAndStoreSystem(ctx, vault.CreateSecretInput{
		Name:       "llmgw-test-key-" + uuid.NewString(),
		SecretType: "api_key",
		Plaintext:  []byte("sk-ant-integration-secret-xyz"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStoreSystem: %v", err)
	}

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $4, 'Alice', 'owner'),
				($2, $5, 'Bob', 'member'),
				($3, $6, 'Carol', 'member')`,
			aliceID, bobID, carolID,
			"alice-"+aliceID.String()+"@example.invalid",
			"bob-"+bobID.String()+"@example.invalid",
			"carol-"+carolID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode, monthly_budget_usd) VALUES
				($1, 'ws-llmgw-a', $3, 'team', 1.000000),
				($2, 'ws-llmgw-b', $3, 'team', 5.000000)`,
			wsAID, wsBID, aliceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $3, 'owner'),
				($1, $4, 'member'),
				($1, $5, 'viewer')`,
			wsAID, wsBID, aliceID, bobID, carolID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id)
			VALUES ($1, $2, 'node-a', 'server_node', $3)`,
			devID, "fp-"+devID.String(), aliceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url, secret_id, is_enabled)
			VALUES ($1, $2, 'anthropic', $3, $4, true)`,
			provID, "prov-llmgw-"+provID.String(), upstream.URL, secMeta.ID,
		); err != nil {
			return err
		}
		// Input $3/1M, Output $15/1M -> 1000 in + 500 out = 0.003000 + 0.007500 = $0.010500
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled)
			VALUES ($1, $2, 'claude-sonnet-4-5', 'Claude Sonnet 4.5', 200000, 8192, '{"tools":true,"reasoning":true,"prompt_cache":true}', '{"input_usd":"3.000000","output_usd":"15.000000"}', true)`,
			modelID, provID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $3, 'agent-a', $5, true),
				($2, $4, 'agent-b', $5, true)`,
			agentAID, agentBID, wsAID, wsBID, modelID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, lease_session_id, lease_device_id, lease_expires_at, fencing_token)
			VALUES ($1, $2, $3, 'wt-a', '/tmp/wt-a', 'main', 'main', 'abc123', NULL, NULL, NULL, 7)`,
			wtAID, wsAID, devID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, worktree_id, agent_id, max_budget_usd, spent_usd, reserved_budget_usd, status, execution_fencing_token) VALUES
				($1, $3, $5, $6, 1.000000, 0.000000, 0.000000, 'active', 7),
				($2, $4, NULL, $7, 2.000000, 0.000000, 0.000000, 'active', NULL)`,
			sessAID, sessBID, wsAID, wsBID, wtAID, agentAID, agentBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE worktrees SET lease_session_id = $2, lease_device_id = $3, lease_expires_at = now() + interval '10 minutes'
			WHERE id = $1`, wtAID, sessAID, devID,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed integration fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{wsAID, wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, provID)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, secMeta.ID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, devID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{aliceID, bobID, carolID})
			return nil
		})
	})

	gwSvc, err := llmgw.NewService(appPool, vaultSvc)
	if err != nil {
		t.Fatalf("llmgw.NewService: %v", err)
	}

	bobScopeA := db.Scope{UserID: &bobID, WorkspaceID: &wsAID}
	carolScopeA := db.Scope{UserID: &carolID, WorkspaceID: &wsAID}

	t.Run("NOBYPASSRLS denies cross-workspace session/message billing and viewer writes", func(t *testing.T) {
		// Bob (member of wsA only) cannot dispatch or query wsB session.
		err := gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId: sessBID.String(),
			Messages:  []*hubv1.ChatMessage{{Role: hubv1.MessageRole_MESSAGE_ROLE_USER, Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "hi"}}}},
		}, nil)
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("cross-workspace session access got %v (code=%v), want CodeNotFound", err, connect.CodeOf(err))
		}

		// Carol (viewer in wsA) cannot insert streaming message in wsA.
		err = gwSvc.ExecuteTurn(ctx, carolScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			FencingToken: 7,
			Messages:     []*hubv1.ChatMessage{{Role: hubv1.MessageRole_MESSAGE_ROLE_USER, Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "hi"}}}},
		}, nil)
		if err == nil {
			t.Fatalf("expected viewer write to be denied by RLS")
		}
	})

	t.Run("fencing_token mismatch rejected", func(t *testing.T) {
		err := gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			FencingToken: 6, // stale
			Messages:     []*hubv1.ChatMessage{{Role: hubv1.MessageRole_MESSAGE_ROLE_USER, Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "hi"}}}},
		}, nil)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("stale fencing token got %v (code=%v), want CodeFailedPrecondition", err, connect.CodeOf(err))
		}
	})

	msg1ID := uuid.New()
	t.Run("end-to-end StreamChat settles 6-dp cost and updates workspace period spend idempotently", func(t *testing.T) {
		var text string
		var completed *hubv1.ChatCompleted
		err := gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			MessageId:    msg1ID.String(),
			FencingToken: 7,
			Messages:     []*hubv1.ChatMessage{{Role: hubv1.MessageRole_MESSAGE_ROLE_USER, Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "hello"}}}},
		}, func(r *hubv1.StreamChatResponse) error {
			if td := r.GetTextDelta(); td != nil {
				text += td.GetText()
			}
			if c := r.GetCompleted(); c != nil {
				completed = c
			}
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteTurn: %v", err)
		}
		if text != "DB integrated reply" || completed == nil || !completed.GetSettled() {
			t.Fatalf("text=%q completed=%+v", text, completed)
		}
		if completed.GetCostUsd() != "0.010500" || completed.GetSessionSpentUsd() != "0.010500" {
			t.Fatalf("unexpected billing strings: %+v", completed)
		}

		// Idempotent SettleMessage replay must return applied=false and NOT double-increment workspace spend.
		replayRes, err := llmgw.SettleMessage(ctx, appPool, &bobScopeA, llmgw.SettleMessageInput{
			MessageID: msg1ID,
			ModelID:   &modelID,
			Status:    "completed",
			Usage:     llmgw.UsageRecord{InputTokens: 1000, OutputTokens: 500},
			CostUSD:   10_500,
		})
		if err != nil {
			t.Fatalf("SettleMessage replay: %v", err)
		}
		if !replayRes.Settled || replayRes.Applied || replayRes.Reason != "already_settled" {
			t.Fatalf("unexpected replay settlement: %+v", replayRes)
		}
		if replayRes.SessionSpentUSD.String() != "0.010500" || replayRes.WorkspacePeriodSpent.String() != "0.010500" {
			t.Fatalf("double-billed on replay! session=%s ws=%s", replayRes.SessionSpentUSD.String(), replayRes.WorkspacePeriodSpent.String())
		}

		// Re-calling ExecuteTurn with the same settled message_id replays without hitting upstream LLM.
		hitsBefore := upstreamHits.Load()
		var replayCompleted *hubv1.ChatCompleted
		err = gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			MessageId:    msg1ID.String(),
			FencingToken: 7,
		}, func(r *hubv1.StreamChatResponse) error {
			if c := r.GetCompleted(); c != nil {
				replayCompleted = c
			}
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteTurn replay: %v", err)
		}
		if upstreamHits.Load() != hitsBefore || replayCompleted == nil || replayCompleted.GetStopReason() != "already_settled" {
			t.Fatalf("expected idempotent replay without upstream hit; hits=%d->%d completed=%+v",
				hitsBefore, upstreamHits.Load(), replayCompleted)
		}
	})

	t.Run("month rollover resets workspace budget_period_spent_usd and unblocks new month", func(t *testing.T) {
		// Simulate previous month exhausted workspace budget ($1.000000 >= $1.000000).
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE workspaces
				SET budget_period_start     = date_trunc('month', now()) - interval '1 month',
				    budget_period_spent_usd = 1.000000
				WHERE id = $1`, wsAID)
			return err
		}); err != nil {
			t.Fatalf("set previous month spend: %v", err)
		}

		msg2ID := uuid.New()
		var completed *hubv1.ChatCompleted
		err := gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			MessageId:    msg2ID.String(),
			FencingToken: 7,
			Messages:     []*hubv1.ChatMessage{{Role: hubv1.MessageRole_MESSAGE_ROLE_USER, Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "new month"}}}},
		}, func(r *hubv1.StreamChatResponse) error {
			if c := r.GetCompleted(); c != nil {
				completed = c
			}
			return nil
		})
		if err != nil {
			t.Fatalf("expected new month rollover to unblock workspace, got %v", err)
		}
		if completed == nil || completed.GetCostUsd() != "0.010500" {
			t.Fatalf("unexpected completed: %+v", completed)
		}

		var periodSpent string
		var periodMatchesCurrentMonth bool
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT budget_period_spent_usd::text,
				       (budget_period_start = date_trunc('month', now()))
				FROM workspaces
				WHERE id = $1`, wsAID,
			).Scan(&periodSpent, &periodMatchesCurrentMonth)
		}); err != nil {
			t.Fatalf("verify rollover: %v", err)
		}
		if !periodMatchesCurrentMonth || periodSpent != "0.010500" {
			t.Fatalf("unexpected post-rollover workspace state: currentMonth=%v spent=%q", periodMatchesCurrentMonth, periodSpent)
		}

		// Rollover captured the closed period before overwriting the accumulator.
		var snapshotCount int
		var snapshotTotal, legacySpent string
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT count(*),
				       COALESCE(max(total_spent_usd), 0)::text,
				       COALESCE(max(dimensions->>'legacy_budget_period_spent_usd'), '')
				FROM usage_period_snapshots
				WHERE workspace_id = $1
				  AND period_kind = 'budget_period'
				  AND period_start = date_trunc('month', now()) - interval '1 month'
				  AND period_end = date_trunc('month', now())`, wsAID,
			).Scan(&snapshotCount, &snapshotTotal, &legacySpent)
		}); err != nil {
			t.Fatalf("read preflight rollover snapshot: %v", err)
		}
		if snapshotCount != 1 || snapshotTotal != "0.000000" || legacySpent != "1.000000" {
			t.Fatalf("preflight snapshot count=%d total=%q legacy=%q, want 1/0.000000/1.000000",
				snapshotCount, snapshotTotal, legacySpent)
		}
	})

	t.Run("session and workspace monthly budget circuit breakers block dispatch", func(t *testing.T) {
		// Workspace budget exceeded in current month.
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE workspaces SET budget_period_spent_usd = 1.000000 WHERE id = $1`, wsAID)
			return err
		}); err != nil {
			t.Fatalf("exhaust workspace budget: %v", err)
		}
		err := gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			FencingToken: 7,
		}, nil)
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("expected CodeResourceExhausted for workspace budget, got %v", err)
		}

		// Restore workspace budget and exhaust session budget via spent + reserved >= max_budget.
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE workspaces SET budget_period_spent_usd = 0.010500 WHERE id = $1`, wsAID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE sessions SET reserved_budget_usd = 0.990000 WHERE id = $1`, sessAID)
			return err
		}); err != nil {
			t.Fatalf("exhaust session budget: %v", err)
		}
		err = gwSvc.ExecuteTurn(ctx, bobScopeA, &hubv1.StreamChatRequest{
			SessionId:    sessAID.String(),
			FencingToken: 7,
		}, nil)
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("expected CodeResourceExhausted for session budget, got %v", err)
		}
	})

	t.Run("settlement locks the session before the message (no deadlock with streaming upsert)", func(t *testing.T) {
		msgID := uuid.New()
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO messages (id, session_id, workspace_id, role, status, cost_usd)
				VALUES ($1, $2, $3, 'assistant', 'streaming', 0.000000)`,
				msgID, sessAID, wsAID)
			return err
		}); err != nil {
			t.Fatalf("seed streaming message: %v", err)
		}

		// Streaming preflight holds the session lock and then upserts the message.
		// Settlement used to take the message lock first and wait for the session,
		// which deadlocked against this exact order.
		sessionLocked := make(chan struct{})
		releaseUpsert := make(chan struct{})
		upsertErr := make(chan error, 1)
		go func() {
			upsertErr <- db.WithScopeTx(ctx, appPool, bobScopeA, func(ctx context.Context, tx pgx.Tx) error {
				var id uuid.UUID
				if err := tx.QueryRow(ctx, `SELECT id FROM sessions WHERE id = $1 FOR UPDATE`, sessAID).Scan(&id); err != nil {
					return err
				}
				close(sessionLocked)
				<-releaseUpsert
				_, err := tx.Exec(ctx, `
					INSERT INTO messages (id, session_id, workspace_id, role, status, cost_usd)
					VALUES ($1, $2, $3, 'assistant', 'completed', 0.000000)
					ON CONFLICT (id) DO UPDATE
					SET status = EXCLUDED.status, cost_usd = EXCLUDED.cost_usd`,
					msgID, sessAID, wsAID)
				return err
			})
		}()

		<-sessionLocked
		settleErr := make(chan error, 1)
		go func() {
			_, err := llmgw.SettleMessage(ctx, appPool, &bobScopeA, llmgw.SettleMessageInput{
				MessageID: msgID,
				Status:    "completed",
				Usage:     llmgw.UsageRecord{InputTokens: 1, OutputTokens: 1},
				CostUSD:   0,
			})
			settleErr <- err
		}()

		// Give settlement time to reach its session lock. On the old message-first
		// order it already holds the message row here, so the upsert below blocks
		// and PostgreSQL reports a deadlock instead of serializing.
		time.Sleep(300 * time.Millisecond)
		close(releaseUpsert)

		if err := <-upsertErr; err != nil {
			t.Fatalf("streaming upsert: %v", err)
		}
		if err := <-settleErr; err != nil {
			t.Fatalf("settle after concurrent upsert: %v", err)
		}
	})
}
