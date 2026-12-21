package llmgw_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/llmgw"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
)

type captureProvider struct {
	mu  sync.Mutex
	req chat.ChatRequest
}

func (p *captureProvider) StreamChat(_ context.Context, req chat.ChatRequest) (<-chan chat.StreamEvent, error) {
	p.mu.Lock()
	p.req = req
	p.mu.Unlock()

	ch := make(chan chat.StreamEvent, 2)
	ch <- chat.StreamEvent{Type: chat.EventTextDelta, Text: "ok"}
	ch <- chat.StreamEvent{Type: chat.EventCompleted, StopReason: "stop"}
	close(ch)
	return ch, nil
}

func (p *captureProvider) lastRequest() chat.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.req
}

type fakeAttachmentLoader struct {
	mu     sync.Mutex
	calls  int
	lastWS uuid.UUID
	lastID uuid.UUID
	loadFn func(workspaceID, attachmentID uuid.UUID) (string, string, []byte, error)
}

func (f *fakeAttachmentLoader) LoadAttachment(_ context.Context, workspaceID, attachmentID uuid.UUID) (string, string, []byte, error) {
	f.mu.Lock()
	f.calls++
	f.lastWS = workspaceID
	f.lastID = attachmentID
	f.mu.Unlock()
	if f.loadFn != nil {
		return f.loadFn(workspaceID, attachmentID)
	}
	return "image/png", "image.png", []byte{1, 2, 3}, nil
}

func (f *fakeAttachmentLoader) snapshot() (int, uuid.UUID, uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.lastWS, f.lastID
}

func newAttachmentGateway(
	t *testing.T,
	scope db.Scope,
	wsID uuid.UUID,
	store *memoryStore,
	opts ...llmgw.ServiceOption,
) (*llmgw.Service, *captureProvider) {
	t.Helper()
	prov := &captureProvider{}
	modelID, providerID := uuid.New(), uuid.New()
	store.preflightFn = func(_ context.Context, received db.Scope, p llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
		return &llmgw.PreflightResult{
			SessionID:      p.SessionID,
			WorkspaceID:    wsID,
			MessageID:      p.MessageID,
			EffectiveScope: received,
			Candidates: []llmgw.ModelCandidate{{
				ModelID:      modelID,
				ProviderID:   providerID,
				ModelCode:    "gpt-4o",
				ProviderName: "openai-compatible",
				ProviderType: "openai_compatible",
				BaseURL:      strPtr("http://127.0.0.1:9"),
				Pricing:      modelcatalog.ModelPricingMicros{InputUSD: 1_000_000, OutputUSD: 2_000_000},
			}},
		}, nil
	}

	allOpts := append([]llmgw.ServiceOption{
		llmgw.WithStore(store),
		llmgw.WithProviderFactory(func(chat.ProviderConfig) (chat.Provider, error) { return prov, nil }),
	}, opts...)
	svc, err := llmgw.NewService(nil, nil, allOpts...)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, prov
}

func strPtr(v string) *string { return &v }

func attachmentRequest(t *testing.T, attachmentID string) *hubv1.StreamChatRequest {
	t.Helper()
	return &hubv1.StreamChatRequest{
		SessionId: uuid.NewString(),
		MessageId: uuid.NewString(),
		Messages: []*hubv1.ChatMessage{{
			Role: hubv1.MessageRole_MESSAGE_ROLE_USER,
			Blocks: []*hubv1.ChatMessageBlock{
				{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "what is in this image?"},
				{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, AttachmentId: attachmentID},
			},
		}},
	}
}

func TestAttachmentForwardingWorkspaceIsolationAndSuccess(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	attachmentID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	store := &memoryStore{}
	loader := &fakeAttachmentLoader{}
	svc, prov := newAttachmentGateway(t, scope, wsID, store, llmgw.WithAttachmentLoader(loader))

	if err := svc.ExecuteTurn(context.Background(), scope, attachmentRequest(t, attachmentID.String()), func(*hubv1.StreamChatResponse) error { return nil }); err != nil {
		t.Fatalf("ExecuteTurn: %v", err)
	}

	calls, gotWS, gotID := loader.snapshot()
	if calls != 1 || gotWS != wsID || gotID != attachmentID {
		t.Fatalf("loader calls=%d ws=%s id=%s, want 1/%s/%s", calls, gotWS, gotID, wsID, attachmentID)
	}

	got := prov.lastRequest()
	if len(got.Messages) != 1 || len(got.Messages[0].Blocks) != 2 {
		t.Fatalf("provider request messages = %#v", got.Messages)
	}
	block := got.Messages[0].Blocks[1]
	if string(block.AttachmentData) != string([]byte{1, 2, 3}) {
		t.Fatalf("provider did not receive inline bytes: %#v", block)
	}
	if block.AttachmentMIMEType != "image/png" || block.AttachmentFilename != "image.png" || block.AttachmentSize != 3 {
		t.Fatalf("attachment metadata not populated: %#v", block)
	}
}

func TestAttachmentForwardingWorkspaceMismatchIsNotFound(t *testing.T) {
	wsA := uuid.New()
	wsB := uuid.New()
	userID := uuid.New()
	attachmentID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsA}
	store := &memoryStore{}
	loader := &fakeAttachmentLoader{
		loadFn: func(workspaceID, _ uuid.UUID) (string, string, []byte, error) {
			if workspaceID != wsA {
				return "", "", nil, errors.Join(chat.ErrAttachmentNotFound, errors.New("cross workspace"))
			}
			return "", "", nil, errors.Join(chat.ErrAttachmentNotFound, errors.New("tombstoned"))
		},
	}
	svc, prov := newAttachmentGateway(t, scope, wsA, store, llmgw.WithAttachmentLoader(loader))

	err := svc.ExecuteTurn(context.Background(), scope, attachmentRequest(t, attachmentID.String()), func(*hubv1.StreamChatResponse) error { return nil })
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("ExecuteTurn error = %v, want NotFound", err)
	}
	if got := prov.lastRequest(); len(got.Messages) != 0 {
		t.Fatalf("provider must not be called for unavailable attachment: %#v", got.Messages)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.settlements) != 1 || store.settlements[0].Status != "failed" {
		t.Fatalf("settlements = %#v, want one failed settlement", store.settlements)
	}

	// The loader must always receive the authenticated session workspace.
	if _, gotWS, _ := loader.snapshot(); gotWS != wsA {
		t.Fatalf("loader workspace = %s, want %s (never %s)", gotWS, wsA, wsB)
	}
}

func TestAttachmentForwardingOversizedPayloadRejected(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	store := &memoryStore{}
	loader := &fakeAttachmentLoader{
		loadFn: func(uuid.UUID, uuid.UUID) (string, string, []byte, error) {
			return "image/png", "huge.png", make([]byte, chat.DefaultMaxAttachmentBytes+1), nil
		},
	}
	svc, prov := newAttachmentGateway(t, scope, wsID, store, llmgw.WithAttachmentLoader(loader))

	err := svc.ExecuteTurn(context.Background(), scope, attachmentRequest(t, uuid.NewString()), func(*hubv1.StreamChatResponse) error { return nil })
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("ExecuteTurn error = %v, want ResourceExhausted", err)
	}
	if got := prov.lastRequest(); len(got.Messages) != 0 {
		t.Fatalf("provider must not be called with oversized payload")
	}
}

func TestAttachmentForwardingWithoutLoaderFailsClosed(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	store := &memoryStore{}
	svc, prov := newAttachmentGateway(t, scope, wsID, store)

	err := svc.ExecuteTurn(context.Background(), scope, attachmentRequest(t, uuid.NewString()), func(*hubv1.StreamChatResponse) error { return nil })
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("ExecuteTurn error = %v, want FailedPrecondition", err)
	}
	if got := prov.lastRequest(); len(got.Messages) != 0 {
		t.Fatalf("provider must not be called without a loader")
	}
}

func TestOpenAIOptionsFromCapabilities(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	store := &memoryStore{}
	caps := []byte(`{"stream_options":true,"max_completion_tokens":true,"file_input":true}`)
	modelID, providerID := uuid.New(), uuid.New()
	store.preflightFn = func(_ context.Context, received db.Scope, p llmgw.PreflightParams) (*llmgw.PreflightResult, error) {
		return &llmgw.PreflightResult{
			SessionID:      p.SessionID,
			WorkspaceID:    wsID,
			MessageID:      p.MessageID,
			EffectiveScope: received,
			Candidates: []llmgw.ModelCandidate{{
				ModelID:          modelID,
				ProviderID:       providerID,
				ModelCode:        "o3",
				ProviderName:     "openai-compatible",
				ProviderType:     "openai_compatible",
				BaseURL:          strPtr("http://127.0.0.1:9"),
				CapabilitiesJSON: caps,
				Pricing:          modelcatalog.ModelPricingMicros{InputUSD: 1_000_000, OutputUSD: 2_000_000},
			}},
		}, nil
	}

	var seen chat.ProviderConfig
	prov := &captureProvider{}
	svc, err := llmgw.NewService(nil, nil,
		llmgw.WithStore(store),
		llmgw.WithProviderFactory(func(cfg chat.ProviderConfig) (chat.Provider, error) {
			seen = cfg
			return prov, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	req := &hubv1.StreamChatRequest{
		SessionId:       uuid.NewString(),
		MessageId:       uuid.NewString(),
		MaxOutputTokens: 99,
		Messages: []*hubv1.ChatMessage{{
			Role:   hubv1.MessageRole_MESSAGE_ROLE_USER,
			Blocks: []*hubv1.ChatMessageBlock{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Text: "hi"}},
		}},
	}
	if err := svc.ExecuteTurn(context.Background(), scope, req, func(*hubv1.StreamChatResponse) error { return nil }); err != nil {
		t.Fatalf("ExecuteTurn: %v", err)
	}
	if !seen.OpenAIOptions.StreamUsage || !seen.OpenAIOptions.MaxCompletionTokens || !seen.OpenAIOptions.FileInput {
		t.Fatalf("capabilities were not mapped to provider options: %#v", seen.OpenAIOptions)
	}
}
