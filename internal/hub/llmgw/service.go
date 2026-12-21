package llmgw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var (
	ErrSessionNotFound         = errors.New("llmgw: session not found")
	ErrSessionTerminal         = errors.New("llmgw: session is in terminal state")
	ErrSessionBudgetExceeded   = errors.New("llmgw: session budget exceeded")
	ErrWorkspaceBudgetExceeded = errors.New("llmgw: workspace monthly budget exceeded")
	ErrWorkspaceInactive       = errors.New("llmgw: workspace is not active")
	ErrStaleFencingToken       = errors.New("llmgw: stale or mismatched fencing_token")
	ErrModelUnavailable        = errors.New("llmgw: no enabled model/provider available")
	ErrEndpointUnavailable     = errors.New("llmgw: device endpoint unavailable")
	ErrMessageInFlight         = errors.New("llmgw: message is already streaming")
)

// SecretDecryptor decrypts provider credentials strictly inside Hub.
type SecretDecryptor interface {
	DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error)
}

// ScopeExtractor retrieves the authenticated db.Scope from a request context.
type ScopeExtractor func(ctx context.Context) (db.Scope, bool)

// AttachmentLoader resolves inline image/PDF bytes for attachment blocks before
// an outbound provider request is built. Implementations MUST scope every lookup
// to workspaceID so an attachment ID from another workspace can never be
// forwarded (cross-tenant content leak).
type AttachmentLoader interface {
	LoadAttachment(ctx context.Context, workspaceID, attachmentID uuid.UUID) (mimeType, filename string, data []byte, err error)
}

// ProviderFactory builds a streaming chat.Provider from resolved config.
type ProviderFactory func(cfg chat.ProviderConfig) (chat.Provider, error)

// PreflightParams carries validated identifiers and capabilities for pre-dispatch checks.
type PreflightParams struct {
	SessionID        uuid.UUID
	MessageID        uuid.UUID
	ParentMessageID  *uuid.UUID
	RequestedModelID *uuid.UUID
	FencingToken     int64
	RequiredCaps     RequiredCapabilities
}

// PreflightResult contains validated session/workspace state and ordered candidate models.
type PreflightResult struct {
	SessionID           uuid.UUID
	WorkspaceID         uuid.UUID
	MessageID           uuid.UUID
	SessionSpentUSD     protocol.USDAmount
	Candidates          []ModelCandidate
	AlreadySettled      bool
	SettledCostUSD      protocol.USDAmount
	SettledUsage        UsageRecord
	EffectiveScope      db.Scope
	SelectedModelCode   string
	ExecutionDeadlineAt *time.Time
}

// Store abstracts PostgreSQL persistence for Hub LLM Gateway orchestration and billing.
type Store interface {
	PreflightAndCreateMessage(ctx context.Context, scope db.Scope, params PreflightParams) (*PreflightResult, error)
	ResolveDeviceEndpoint(ctx context.Context, endpointID uuid.UUID) (baseURL string, authSecretID *uuid.UUID, err error)
	SettleMessage(ctx context.Context, scope *db.Scope, input SettleMessageInput) (*SettlementResult, error)
}

// ServiceOption configures an llmgw Service.
type ServiceOption func(*Service)

// WithScopeExtractor overrides how db.Scope is extracted from incoming contexts.
func WithScopeExtractor(fn ScopeExtractor) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.scopeExtractor = fn
		}
	}
}

// WithProviderFactory overrides how upstream chat.Provider adapters are constructed.
func WithProviderFactory(fn ProviderFactory) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.providerFactory = fn
		}
	}
}

// WithAttachmentLoader installs the storage-backed attachment byte loader used
// to inline image/PDF content before dispatch. Without it, attachment blocks are
// rejected by the adapters exactly as before.
func WithAttachmentLoader(loader AttachmentLoader) ServiceOption {
	return func(s *Service) {
		if loader != nil {
			s.attachmentLoader = loader
		}
	}
}

// WithHTTPClient configures the HTTP client passed to upstream chat.Provider adapters.
func WithHTTPClient(c *http.Client) ServiceOption {
	return func(s *Service) {
		if c != nil {
			s.httpClient = c
		}
	}
}

// WithCircuitBreaker configures a custom CircuitBreakerRegistry.
func WithCircuitBreaker(cb *CircuitBreakerRegistry) ServiceOption {
	return func(s *Service) {
		if cb != nil {
			s.circuitBreaker = cb
		}
	}
}

// WithRetryConfig configures exponential backoff retries on 429/5xx errors.
func WithRetryConfig(cfg RetryConfig) ServiceOption {
	return func(s *Service) {
		s.retryConfig = cfg.withDefaults()
	}
}

// WithRedactor overrides the outbound 3-exit secret redactor.
func WithRedactor(r *protocol.Redactor) ServiceOption {
	return func(s *Service) {
		if r != nil {
			s.redactor = r
		}
	}
}

// WithAllowUnredactedInternalOllama controls whether internal Ollama endpoints skip cloud redaction.
func WithAllowUnredactedInternalOllama(allow bool) ServiceOption {
	return func(s *Service) {
		s.allowUnredactedInternalOllama = allow
	}
}

// WithClock overrides the clock source for deadline checks (intended for deterministic tests).
func WithClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithStore overrides the persistence Store (intended for deterministic unit tests).
func WithStore(store Store) ServiceOption {
	return func(s *Service) {
		if store != nil {
			s.store = store
		}
	}
}

// Service implements Hub-first LLM Gateway orchestration, secret decryption, cloud redaction,
// budget/fencing enforcement, circuit breaker + fallback, and 6-decimal idempotent billing.
type Service struct {
	pool                          *pgxpool.Pool
	store                         Store
	secrets                       SecretDecryptor
	scopeExtractor                ScopeExtractor
	attachmentLoader              AttachmentLoader
	providerFactory               ProviderFactory
	httpClient                    *http.Client
	circuitBreaker                *CircuitBreakerRegistry
	retryConfig                   RetryConfig
	redactor                      *protocol.Redactor
	allowUnredactedInternalOllama bool
	now                           func() time.Time
}

// NewService constructs a Hub LLM Gateway Service.
func NewService(pool *pgxpool.Pool, secrets SecretDecryptor, opts ...ServiceOption) (*Service, error) {
	s := &Service{
		pool:            pool,
		secrets:         secrets,
		scopeExtractor:  auth.ScopeFromContext,
		providerFactory: chat.NewProvider,
		circuitBreaker:  NewCircuitBreakerRegistry(CircuitConfig{}),
		retryConfig:     RetryConfig{}.withDefaults(),
		redactor:        protocol.DefaultRedactor,
		now:             time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.store == nil {
		if pool == nil {
			return nil, db.ErrNilPool
		}
		s.store = &pgStore{
			pool: pool,
			now:  s.now,
		}
	}
	return s, nil
}

// StreamChat implements the HubControlService.StreamChat bidirectional streaming RPC.
func (s *Service) StreamChat(
	ctx context.Context,
	stream *connect.BidiStream[hubv1.StreamChatRequest, hubv1.StreamChatResponse],
) error {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}

	req, err := stream.Receive()
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("receive initial StreamChatRequest: %w", err))
	}
	if req == nil || req.GetCancel() {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("initial StreamChatRequest must not be cancel"))
	}

	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	var clientCancelled atomic.Bool
	go func() {
		for {
			msg, recvErr := stream.Receive()
			if recvErr != nil {
				return
			}
			if msg != nil && msg.GetCancel() {
				clientCancelled.Store(true)
				cancelTurn()
				return
			}
		}
	}()

	return s.executeTurn(turnCtx, ctx, scope, req, func(resp *hubv1.StreamChatResponse) error {
		return stream.Send(resp)
	}, &clientCancelled)
}

// ExecuteTurn runs a single LLM gateway turn with a callback sink (useful for Hub-internal
// orchestrators and deterministic unit/integration tests).
func (s *Service) ExecuteTurn(
	ctx context.Context,
	scope db.Scope,
	req *hubv1.StreamChatRequest,
	emit func(*hubv1.StreamChatResponse) error,
) error {
	var cancelled atomic.Bool
	return s.executeTurn(ctx, ctx, scope, req, emit, &cancelled)
}

func (s *Service) executeTurn(
	turnCtx context.Context,
	rpcCtx context.Context,
	scope db.Scope,
	req *hubv1.StreamChatRequest,
	emit func(*hubv1.StreamChatResponse) error,
	clientCancelled *atomic.Bool,
) error {
	if req == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("StreamChatRequest is required"))
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	var messageID uuid.UUID
	if strings.TrimSpace(req.GetMessageId()) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(req.GetMessageId()))
		if err != nil || parsed == uuid.Nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid message_id"))
		}
		messageID = parsed
	} else if idemKey := strings.TrimSpace(req.GetIdempotencyKey()); idemKey != "" {
		// Derive a stable message id so retries sharing an idempotency key
		// replay the original turn instead of issuing a second provider call.
		messageID = uuid.NewSHA1(sessionID, []byte("llmgw:message:"+idemKey))
	} else {
		messageID, err = uuid.NewV7()
		if err != nil {
			messageID = uuid.New()
		}
	}

	var parentMessageID *uuid.UUID
	if strings.TrimSpace(req.GetParentMessageId()) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(req.GetParentMessageId()))
		if err != nil || parsed == uuid.Nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid parent_message_id"))
		}
		parentMessageID = &parsed
	}

	var requestedModelID *uuid.UUID
	if strings.TrimSpace(req.GetModelId()) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(req.GetModelId()))
		if err != nil || parsed == uuid.Nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid model_id"))
		}
		requestedModelID = &parsed
	}

	if req.GetFencingToken() < 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("fencing_token must be non-negative"))
	}

	preflight, err := s.store.PreflightAndCreateMessage(turnCtx, scope, PreflightParams{
		SessionID:        sessionID,
		MessageID:        messageID,
		ParentMessageID:  parentMessageID,
		RequestedModelID: requestedModelID,
		FencingToken:     req.GetFencingToken(),
		RequiredCaps: RequiredCapabilities{
			Tools:       len(req.GetTools()) > 0,
			Reasoning:   req.GetEnableThinking(),
			PromptCache: req.GetEnablePromptCache(),
		},
	})
	if err != nil {
		return toConnectError(err)
	}

	// Idempotent replay if message_id was already settled in a previous attempt.
	if preflight.AlreadySettled {
		seq := int32(0)
		if emit != nil {
			if err := emit(&hubv1.StreamChatResponse{
				SessionId: sessionID.String(),
				MessageId: messageID.String(),
				SeqIndex:  seq,
				Event: &hubv1.StreamChatResponse_Usage{
					Usage: &hubv1.ChatUsage{
						InputTokens:      preflight.SettledUsage.InputTokens,
						OutputTokens:     preflight.SettledUsage.OutputTokens,
						CacheReadTokens:  preflight.SettledUsage.CacheReadTokens,
						CacheWriteTokens: preflight.SettledUsage.CacheWriteTokens,
						CostUsd:          preflight.SettledCostUSD.String(),
						SessionSpentUsd:  preflight.SessionSpentUSD.String(),
					},
				},
			}); err != nil {
				return err
			}
			seq++
			if err := emit(&hubv1.StreamChatResponse{
				SessionId: sessionID.String(),
				MessageId: messageID.String(),
				SeqIndex:  seq,
				Event: &hubv1.StreamChatResponse_Completed{
					Completed: &hubv1.ChatCompleted{
						StopReason:      "already_settled",
						CostUsd:         preflight.SettledCostUSD.String(),
						SessionSpentUsd: preflight.SessionSpentUSD.String(),
						Settled:         true,
					},
				},
			}); err != nil {
				return err
			}
		}
		return nil
	}

	if len(preflight.Candidates) == 0 {
		return toConnectError(ErrModelUnavailable)
	}
	if preflight.ExecutionDeadlineAt != nil {
		var cancelDeadline context.CancelFunc
		turnCtx, cancelDeadline = context.WithDeadline(turnCtx, *preflight.ExecutionDeadlineAt)
		defer cancelDeadline()
	}

	baseChatReq := protoToChatRequest(req)
	// Inline attachment bytes inside the authenticated session workspace before
	// any provider request is built. Attachment IDs are never trusted from the
	// client: the loader filters by preflight.WorkspaceID and by verify state.
	if err := s.resolveAttachments(turnCtx, preflight.WorkspaceID, &baseChatReq); err != nil {
		return s.settleFailedTurn(rpcCtx, preflight, messageID, err)
	}

	var (
		selectedCand *ModelCandidate
		evCh         <-chan chat.StreamEvent
		lastCallErr  error
	)

	for i := range preflight.Candidates {
		cand := preflight.Candidates[i]
		if !s.circuitBreaker.Allow(cand.ProviderID) {
			lastCallErr = fmt.Errorf("provider %s (%s) circuit breaker open", cand.ProviderName, cand.ProviderID)
			continue
		}

		provCfg, cfgErr := s.buildProviderConfig(turnCtx, cand)
		if cfgErr != nil {
			s.circuitBreaker.ReleaseProbe(cand.ProviderID)
			lastCallErr = cfgErr
			continue
		}
		provCfg.ExtraHeaders = withSessionHeader(provCfg.ExtraHeaders, preflight.SessionID)
		prov, provErr := s.providerFactory(provCfg)
		if provErr != nil {
			s.circuitBreaker.ReleaseProbe(cand.ProviderID)
			lastCallErr = provErr
			continue
		}

		outboundReq := s.PrepareOutboundRequest(baseChatReq, cand.ProviderType, cand.ModelCode)
		ch, callErr := retryWithBackoff(turnCtx, s.retryConfig, func() (<-chan chat.StreamEvent, error) {
			return prov.StreamChat(turnCtx, outboundReq)
		})
		if callErr == nil {
			selectedCand = &cand
			evCh = ch
			break
		}

		lastCallErr = callErr
		if turnCtx.Err() != nil {
			s.circuitBreaker.ReleaseProbe(cand.ProviderID)
			break
		}
		if shouldTripBreaker(callErr) {
			s.circuitBreaker.RecordFailure(cand.ProviderID)
		} else {
			s.circuitBreaker.ReleaseProbe(cand.ProviderID)
		}
	}

	if evCh == nil || selectedCand == nil {
		finalStatus := "failed"
		if clientCancelled.Load() || errors.Is(turnCtx.Err(), context.Canceled) {
			finalStatus = "aborted"
		}
		settleCtx, cancelSettle := context.WithTimeout(context.WithoutCancel(rpcCtx), 10*time.Second)
		defer cancelSettle()
		_, _ = s.store.SettleMessage(settleCtx, &preflight.EffectiveScope, SettleMessageInput{
			MessageID: messageID,
			Status:    finalStatus,
			Usage:     UsageRecord{},
			CostUSD:   0,
		})
		if clientCancelled.Load() {
			return connect.NewError(connect.CodeCanceled, errors.New("stream cancelled by client"))
		}
		if lastCallErr != nil {
			return toConnectError(lastCallErr)
		}
		return toConnectError(ErrModelUnavailable)
	}

	var (
		seqIndex        int32
		emittedText     strings.Builder
		emittedThinking strings.Builder
		emittedToolArgs strings.Builder
		finalUsage      *chat.TokenUsage
		stopReason      string
		streamErr       error
		completed       bool
	)

	sendResp := func(ev *hubv1.StreamChatResponse) error {
		if emit == nil {
			return nil
		}
		err := emit(ev)
		seqIndex++
		return err
	}

	for ev := range evCh {
		switch ev.Type {
		case chat.EventTextDelta:
			emittedText.WriteString(ev.Text)
			if err := sendResp(&hubv1.StreamChatResponse{
				SessionId: sessionID.String(),
				MessageId: messageID.String(),
				SeqIndex:  seqIndex,
				Event: &hubv1.StreamChatResponse_TextDelta{
					TextDelta: &hubv1.ChatTextDelta{Text: ev.Text},
				},
			}); err != nil {
				streamErr = err
			}

		case chat.EventThinkingDelta:
			emittedThinking.WriteString(ev.Thinking)
			if err := sendResp(&hubv1.StreamChatResponse{
				SessionId: sessionID.String(),
				MessageId: messageID.String(),
				SeqIndex:  seqIndex,
				Event: &hubv1.StreamChatResponse_ThinkingDelta{
					ThinkingDelta: &hubv1.ChatThinkingDelta{
						Thinking:         ev.Thinking,
						Provider:         ev.Provider,
						Signature:        ev.Signature,
						ThoughtSignature: ev.ThoughtSignature,
					},
				},
			}); err != nil {
				streamErr = err
			}

		case chat.EventToolUseDelta:
			emittedToolArgs.WriteString(ev.ArgumentsJSONDelta)
			if err := sendResp(&hubv1.StreamChatResponse{
				SessionId: sessionID.String(),
				MessageId: messageID.String(),
				SeqIndex:  seqIndex,
				Event: &hubv1.StreamChatResponse_ToolUseDelta{
					ToolUseDelta: &hubv1.ChatToolUseDelta{
						ToolCallId:         ev.ToolCallID,
						ToolName:           ev.ToolName,
						ArgumentsJsonDelta: ev.ArgumentsJSONDelta,
						Complete:           ev.ToolCallComplete,
					},
				},
			}); err != nil {
				streamErr = err
			}

		case chat.EventUsage:
			if ev.Usage != nil {
				u := *ev.Usage
				finalUsage = &u
			}

		case chat.EventCompleted:
			completed = true
			stopReason = ev.StopReason

		case chat.EventError:
			streamErr = ev.Error
		}
	}

	if !completed && streamErr == nil && !clientCancelled.Load() && turnCtx.Err() == nil {
		streamErr = errors.New("provider stream ended without completion")
	}

	hasPartialOutput := emittedText.Len() > 0 || emittedThinking.Len() > 0 || emittedToolArgs.Len() > 0
	isAborted := clientCancelled.Load() || turnCtx.Err() != nil || (streamErr != nil && hasPartialOutput)

	var finalStatus string
	var usageRec UsageRecord
	switch {
	case completed && streamErr == nil && !clientCancelled.Load():
		s.circuitBreaker.RecordSuccess(selectedCand.ProviderID)
		finalStatus = "completed"
		if finalUsage != nil {
			usageRec = UsageRecord{
				InputTokens:      finalUsage.InputTokens,
				OutputTokens:     finalUsage.OutputTokens,
				CacheReadTokens:  finalUsage.CacheReadTokens,
				CacheWriteTokens: finalUsage.CacheWriteTokens,
			}
		} else {
			usageRec = EstimateAbortedUsage(
				baseChatReq,
				emittedText.String(),
				emittedThinking.String(),
				emittedToolArgs.String(),
				nil,
			)
		}
	case isAborted:
		if streamErr != nil && shouldTripBreaker(streamErr) {
			s.circuitBreaker.RecordFailure(selectedCand.ProviderID)
		} else {
			s.circuitBreaker.ReleaseProbe(selectedCand.ProviderID)
		}
		finalStatus = "aborted"
		usageRec = EstimateAbortedUsage(
			baseChatReq,
			emittedText.String(),
			emittedThinking.String(),
			emittedToolArgs.String(),
			finalUsage,
		)
	default:
		if streamErr != nil && shouldTripBreaker(streamErr) {
			s.circuitBreaker.RecordFailure(selectedCand.ProviderID)
		} else {
			s.circuitBreaker.ReleaseProbe(selectedCand.ProviderID)
		}
		finalStatus = "failed"
		if finalUsage != nil {
			usageRec = UsageRecord{
				InputTokens:      finalUsage.InputTokens,
				OutputTokens:     finalUsage.OutputTokens,
				CacheReadTokens:  finalUsage.CacheReadTokens,
				CacheWriteTokens: finalUsage.CacheWriteTokens,
			}
		}
	}

	costUSD, err := ComputeMessageCost(selectedCand.Pricing, chat.TokenUsage{
		InputTokens:      usageRec.InputTokens,
		OutputTokens:     usageRec.OutputTokens,
		CacheReadTokens:  usageRec.CacheReadTokens,
		CacheWriteTokens: usageRec.CacheWriteTokens,
	})
	if err != nil {
		return toConnectError(err)
	}

	settleCtx, cancelSettle := context.WithTimeout(context.WithoutCancel(rpcCtx), 10*time.Second)
	defer cancelSettle()

	settled, settleErr := s.store.SettleMessage(settleCtx, &preflight.EffectiveScope, SettleMessageInput{
		MessageID: messageID,
		ModelID:   &selectedCand.ModelID,
		Status:    finalStatus,
		Usage:     usageRec,
		CostUSD:   costUSD,
	})
	if settleErr != nil {
		return toConnectError(settleErr)
	}

	if (finalStatus == "completed" || finalStatus == "aborted") && rpcCtx.Err() == nil {
		if err := sendResp(&hubv1.StreamChatResponse{
			SessionId: sessionID.String(),
			MessageId: messageID.String(),
			SeqIndex:  seqIndex,
			Event: &hubv1.StreamChatResponse_Usage{
				Usage: &hubv1.ChatUsage{
					InputTokens:      usageRec.InputTokens,
					OutputTokens:     usageRec.OutputTokens,
					CacheReadTokens:  usageRec.CacheReadTokens,
					CacheWriteTokens: usageRec.CacheWriteTokens,
					CostUsd:          settled.CostUSD.String(),
					SessionSpentUsd:  settled.SessionSpentUSD.String(),
				},
			},
		}); err != nil && streamErr == nil {
			streamErr = err
		}

		if finalStatus == "completed" && streamErr == nil {
			if err := sendResp(&hubv1.StreamChatResponse{
				SessionId: sessionID.String(),
				MessageId: messageID.String(),
				SeqIndex:  seqIndex,
				Event: &hubv1.StreamChatResponse_Completed{
					Completed: &hubv1.ChatCompleted{
						StopReason:      stopReason,
						CostUsd:         settled.CostUSD.String(),
						SessionSpentUsd: settled.SessionSpentUSD.String(),
						Settled:         settled.Settled,
					},
				},
			}); err != nil {
				return err
			}
			return nil
		}
	}

	if streamErr != nil && rpcCtx.Err() == nil {
		_ = sendResp(&hubv1.StreamChatResponse{
			SessionId: sessionID.String(),
			MessageId: messageID.String(),
			SeqIndex:  seqIndex,
			Event: &hubv1.StreamChatResponse_Error{
				Error: &hubv1.ChatError{
					Code:      "upstream_stream_error",
					Message:   streamErr.Error(),
					Retryable: chat.IsRetryable(streamErr),
				},
			},
		})
		return toConnectError(streamErr)
	}
	if clientCancelled.Load() || turnCtx.Err() != nil {
		return connect.NewError(connect.CodeCanceled, errors.New("stream aborted"))
	}
	return nil
}

// resolveAttachments replaces attachment ID references with inline bytes loaded
// from the workspace-scoped storage loader, then re-validates caps/MIME on the
// loaded payload. Errors deliberately name only the attachment ID (never bytes).
func (s *Service) resolveAttachments(ctx context.Context, workspaceID uuid.UUID, req *chat.ChatRequest) error {
	if req == nil {
		return nil
	}
	hasAttachment := false
	for mi := range req.Messages {
		for bi := range req.Messages[mi].Blocks {
			block := &req.Messages[mi].Blocks[bi]
			if block.Type != protocol.BlockTypeAttachment {
				continue
			}
			hasAttachment = true
			if len(block.AttachmentData) > 0 {
				continue
			}
			attachmentID := strings.TrimSpace(block.AttachmentID)
			parsed, err := uuid.Parse(attachmentID)
			if err != nil || parsed == uuid.Nil {
				return fmt.Errorf("%w: invalid attachment_id %q", chat.ErrAttachmentInvalid, attachmentID)
			}
			if s.attachmentLoader == nil {
				return fmt.Errorf("%w: attachment %q requires the Hub attachment loader to be configured",
					chat.ErrUnsupportedAttachment, attachmentID)
			}
			if workspaceID == uuid.Nil {
				return fmt.Errorf("%w: attachment %q has no workspace scope", chat.ErrAttachmentNotFound, attachmentID)
			}
			mimeType, filename, data, err := s.attachmentLoader.LoadAttachment(ctx, workspaceID, parsed)
			if err != nil {
				return err
			}
			block.AttachmentMIMEType = mimeType
			block.AttachmentFilename = filename
			block.AttachmentData = data
			block.AttachmentSize = int64(len(data))
		}
	}
	if !hasAttachment {
		return nil
	}
	// Server-side defense in depth: even a compromised/buggy loader cannot push
	// an oversized or disallowed payload to a provider.
	return chat.ValidateAttachmentMessages(req.Messages, chat.DefaultAttachmentLimits())
}

// settleFailedTurn records a terminal failure before dispatch so a pre-dispatch
// attachment error never leaves the message row stuck in "streaming".
func (s *Service) settleFailedTurn(rpcCtx context.Context, preflight *PreflightResult, messageID uuid.UUID, cause error) error {
	status := "failed"
	if errors.Is(cause, context.Canceled) {
		status = "aborted"
	}
	settleCtx, cancelSettle := context.WithTimeout(context.WithoutCancel(rpcCtx), 10*time.Second)
	defer cancelSettle()
	_, _ = s.store.SettleMessage(settleCtx, &preflight.EffectiveScope, SettleMessageInput{
		MessageID: messageID,
		Status:    status,
		Usage:     UsageRecord{},
		CostUSD:   0,
	})
	return toConnectError(cause)
}

// PrepareOutboundRequest applies the Hub's cloud egress secret redaction policy to
// system_prompt and conversation blocks before calling an upstream LLM provider.
func (s *Service) PrepareOutboundRequest(base chat.ChatRequest, providerType, modelCode string) chat.ChatRequest {
	req := base
	req.ModelCode = modelCode

	if strings.EqualFold(providerType, "ollama") && s.allowUnredactedInternalOllama {
		return req
	}

	redactedSys, _ := s.redactor.RedactText(req.SystemPrompt)
	req.SystemPrompt = redactedSys

	redactedMsgs := make([]chat.ChatMessage, len(req.Messages))
	for i, m := range req.Messages {
		rm := chat.ChatMessage{
			Role:   m.Role,
			Blocks: make([]chat.ChatBlock, len(m.Blocks)),
		}
		for j, b := range m.Blocks {
			rb := b
			if rb.Text != "" {
				rb.Text, _ = s.redactor.RedactText(rb.Text)
			}
			if rb.Thinking != "" {
				rb.Thinking, _ = s.redactor.RedactText(rb.Thinking)
			}
			if rb.ArgumentsJSON != "" {
				outBytes, _ := s.redactor.RedactJSON([]byte(rb.ArgumentsJSON))
				rb.ArgumentsJSON = string(outBytes)
			}
			if rb.ResultJSON != "" {
				if json.Valid([]byte(rb.ResultJSON)) {
					outBytes, _ := s.redactor.RedactJSON([]byte(rb.ResultJSON))
					rb.ResultJSON = string(outBytes)
				} else {
					rb.ResultJSON, _ = s.redactor.RedactText(rb.ResultJSON)
				}
			}
			rm.Blocks[j] = rb
		}
		redactedMsgs[i] = rm
	}
	req.Messages = redactedMsgs
	return req
}

func (s *Service) buildProviderConfig(ctx context.Context, cand ModelCandidate) (chat.ProviderConfig, error) {
	var baseURL string
	if cand.BaseURL != nil {
		baseURL = strings.TrimSpace(*cand.BaseURL)
	}
	secretID := cand.SecretID

	if cand.DeviceEndpointID != nil {
		resolvedURL, epSecretID, err := s.store.ResolveDeviceEndpoint(ctx, *cand.DeviceEndpointID)
		if err != nil {
			return chat.ProviderConfig{}, err
		}
		baseURL = resolvedURL
		if secretID == nil {
			secretID = epSecretID
		}
	}

	var apiKey string
	if secretID != nil {
		if s.secrets == nil {
			return chat.ProviderConfig{}, errors.New("llmgw: vault secret decryptor is not configured")
		}
		dec, err := s.secrets.DecryptSecretSystem(ctx, *secretID)
		if err != nil {
			return chat.ProviderConfig{}, fmt.Errorf("llmgw: decrypt provider secret: %w", err)
		}
		apiKey = string(dec.Plaintext)
	}

	headers := make(map[string]string)
	if len(bytes.TrimSpace(cand.ExtraHeadersJSON)) > 0 {
		_ = json.Unmarshal(cand.ExtraHeadersJSON, &headers)
	}

	return chat.ProviderConfig{
		ProviderType:  cand.ProviderType,
		BaseURL:       baseURL,
		APIKey:        apiKey,
		ExtraHeaders:  headers,
		HTTPClient:    s.httpClient,
		OpenAIOptions: openAIOptionsFromCapabilities(cand.CapabilitiesJSON),
	}, nil
}

// withSessionHeader returns a copy of headers with the per-session routing
// header set, replacing any case-insensitive duplicate from provider config.
func withSessionHeader(headers map[string]string, sessionID uuid.UUID) map[string]string {
	out := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "X-Session-Id") {
			continue
		}
		out[k] = v
	}
	out["X-Session-Id"] = sessionID.String()
	return out
}

// openAIOptionsFromCapabilities maps optional OpenAI-compatible protocol
// features declared on the catalog model onto adapter options. Unknown or
// malformed capability JSON keeps the conservative defaults so a bad catalog
// row degrades to baseline compatibility instead of breaking every request.
func openAIOptionsFromCapabilities(raw []byte) chat.OpenAIOptions {
	if len(bytes.TrimSpace(raw)) == 0 {
		return chat.OpenAIOptions{}
	}
	var caps map[string]any
	if err := json.Unmarshal(raw, &caps); err != nil {
		return chat.OpenAIOptions{}
	}
	boolCap := func(key string) bool {
		value, ok := caps[key].(bool)
		return ok && value
	}
	return chat.OpenAIOptions{
		StreamUsage:         boolCap("stream_options"),
		MaxCompletionTokens: boolCap("max_completion_tokens"),
		FileInput:           boolCap("file_input"),
	}
}

type pgStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func (p *pgStore) SettleMessage(ctx context.Context, scope *db.Scope, input SettleMessageInput) (*SettlementResult, error) {
	return SettleMessage(ctx, p.pool, scope, input)
}

func (p *pgStore) ResolveDeviceEndpoint(ctx context.Context, endpointID uuid.UUID) (string, *uuid.UUID, error) {
	var (
		protoStr     string
		port         int32
		basePath     string
		authSecretID *uuid.UUID
		wgIP         *netip.Prefix
		deviceStatus string
	)
	err := db.WithSystemTx(ctx, p.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT de.protocol, de.port, de.base_path, de.auth_secret_id, d.wg_ip, d.status
			FROM device_endpoints de
			JOIN devices d ON d.id = de.device_id
			WHERE de.id = $1`, endpointID,
		).Scan(&protoStr, &port, &basePath, &authSecretID, &wgIP, &deviceStatus)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil, ErrEndpointUnavailable
		}
		return "", nil, err
	}
	if deviceStatus == "revoked" || wgIP == nil || !wgIP.Addr().IsValid() {
		return "", nil, ErrEndpointUnavailable
	}
	scheme := protoStr
	if scheme != "http" && scheme != "https" {
		scheme = "http"
	}
	if basePath != "" && !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	return fmt.Sprintf("%s://%s:%d%s", scheme, wgIP.Addr().String(), port, strings.TrimRight(basePath, "/")), authSecretID, nil
}

func (p *pgStore) PreflightAndCreateMessage(
	ctx context.Context,
	scope db.Scope,
	params PreflightParams,
) (*PreflightResult, error) {
	effectiveScope := scope
	if effectiveScope.WorkspaceID == nil {
		if err := db.WithScopeReadOnlyTx(ctx, p.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
			var wsID uuid.UUID
			err := tx.QueryRow(ctx, `SELECT workspace_id FROM sessions WHERE id = $1`, params.SessionID).Scan(&wsID)
			if err != nil {
				return err
			}
			effectiveScope.WorkspaceID = &wsID
			return nil
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrSessionNotFound
			}
			return nil, err
		}
	}

	var out PreflightResult
	out.EffectiveScope = effectiveScope
	out.SessionID = params.SessionID
	out.MessageID = params.MessageID

	err := db.WithScopeTx(ctx, p.pool, effectiveScope, func(ctx context.Context, tx pgx.Tx) error {
		// Serialize concurrent retries that target the same message id so only
		// one of them can create the streaming row and call the provider.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, params.MessageID.String()); err != nil {
			return err
		}
		var (
			wsID               uuid.UUID
			worktreeID         *uuid.UUID
			sessionDeviceID    *uuid.UUID
			modelOverrideID    *uuid.UUID
			agentModelID       uuid.UUID
			maxBudgetNum       pgtype.Numeric
			spentNum           pgtype.Numeric
			reservedNum        pgtype.Numeric
			sessionStatus      string
			sessFencingToken   *int64
			execDeadlineAt     *time.Time
			wtFencingToken     *int64
			wtLeaseSessionID   *uuid.UUID
			wsStatus           string
			wsMonthlyBudgetNum pgtype.Numeric
			wsPeriodStart      time.Time
			wsPeriodSpentNum   pgtype.Numeric
			periodRolloverDue  bool
		)
		err := tx.QueryRow(ctx, `
			SELECT
			    s.workspace_id,
			    s.worktree_id,
			    s.device_id,
			    s.model_override_id,
			    a.model_id,
			    s.max_budget_usd,
			    s.spent_usd,
			    s.reserved_budget_usd,
			    s.status,
			    s.execution_fencing_token,
			    s.execution_deadline_at,
			    w.fencing_token,
			    w.lease_session_id,
			    ws.status,
			    ws.monthly_budget_usd,
			    ws.budget_period_start,
			    ws.budget_period_spent_usd,
			    (date_trunc('month', now()) > ws.budget_period_start)
			FROM sessions s
			JOIN agents a ON a.id = s.agent_id
			JOIN workspaces ws ON ws.id = s.workspace_id
			LEFT JOIN worktrees w ON w.id = s.worktree_id
			WHERE s.id = $1
			FOR UPDATE OF s`, params.SessionID,
		).Scan(
			&wsID,
			&worktreeID,
			&sessionDeviceID,
			&modelOverrideID,
			&agentModelID,
			&maxBudgetNum,
			&spentNum,
			&reservedNum,
			&sessionStatus,
			&sessFencingToken,
			&execDeadlineAt,
			&wtFencingToken,
			&wtLeaseSessionID,
			&wsStatus,
			&wsMonthlyBudgetNum,
			&wsPeriodStart,
			&wsPeriodSpentNum,
			&periodRolloverDue,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSessionNotFound
			}
			return err
		}
		out.WorkspaceID = wsID
		out.ExecutionDeadlineAt = execDeadlineAt

		if wsStatus != "active" {
			return ErrWorkspaceInactive
		}

		// Idempotent replay takes precedence over terminal/deadline/fence/budget
		// checks: a message that already settled must replay its stored result
		// even if the session has since completed or its safe-to-retry window
		// has changed. The lookup is bound to this session/workspace so a caller
		// cannot target another session's message id.
		var (
			existingSessionID   uuid.UUID
			existingWorkspaceID uuid.UUID
			existingStatus      string
			existingSettledAt   *time.Time
			existingCostNum     pgtype.Numeric
			existingUsageRaw    []byte
		)
		err = tx.QueryRow(ctx, `
			SELECT session_id, workspace_id, status, settled_at, cost_usd, token_usage
			FROM messages
			WHERE id = $1`, params.MessageID,
		).Scan(&existingSessionID, &existingWorkspaceID, &existingStatus, &existingSettledAt, &existingCostNum, &existingUsageRaw)
		if err == nil {
			if existingSessionID != params.SessionID || existingWorkspaceID != wsID {
				return fmt.Errorf("%w: message belongs to another session", ErrStaleFencingToken)
			}
			if existingSettledAt != nil {
				out.AlreadySettled = true
				out.SettledCostUSD, _ = protocol.FromPGNumeric(existingCostNum)
				_ = json.Unmarshal(existingUsageRaw, &out.SettledUsage)
				return nil
			}
			return fmt.Errorf("%w: status=%s", ErrMessageInFlight, existingStatus)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		switch sessionStatus {
		case "completed", "failed", "aborted", "archived":
			return fmt.Errorf("%w: status=%s", ErrSessionTerminal, sessionStatus)
		}
		if execDeadlineAt != nil && !execDeadlineAt.After(p.now()) {
			return fmt.Errorf("%w: execution deadline exceeded", ErrSessionTerminal)
		}

		// Enforce fencing_token against the session and the worktree's current
		// holder. Once another session takes the worktree over, the old holder
		// must not continue issuing LLM turns even though its session token is
		// still stored on the session row.
		reqFence := params.FencingToken
		if sessFencingToken != nil {
			if reqFence != *sessFencingToken {
				return fmt.Errorf("%w: expected session fencing_token=%d got=%d", ErrStaleFencingToken, *sessFencingToken, reqFence)
			}
		} else if reqFence != 0 {
			return fmt.Errorf("%w: unexpected fencing_token=%d when session has no active epoch", ErrStaleFencingToken, reqFence)
		}
		if worktreeID != nil && wtFencingToken != nil {
			if sessFencingToken == nil || *sessFencingToken != *wtFencingToken {
				return fmt.Errorf("%w: expected worktree fencing_token=%d got=%d", ErrStaleFencingToken, *wtFencingToken, reqFence)
			}
			if wtLeaseSessionID != nil && *wtLeaseSessionID != params.SessionID {
				return fmt.Errorf("%w: worktree is leased by another session", ErrStaleFencingToken)
			}
		}

		// Session budget circuit breaker: spent_usd + reserved_budget_usd >= max_budget_usd.
		maxBudget, err := protocol.FromPGNumeric(maxBudgetNum)
		if err != nil {
			return err
		}
		spent, err := protocol.FromPGNumeric(spentNum)
		if err != nil {
			return err
		}
		reserved, err := protocol.FromPGNumeric(reservedNum)
		if err != nil {
			return err
		}
		out.SessionSpentUSD = spent
		committed, err := protocol.CheckedAdd(spent, reserved)
		if err != nil {
			return err
		}
		if committed >= maxBudget {
			return fmt.Errorf("%w: spent+reserved=%s max=%s", ErrSessionBudgetExceeded, committed.String(), maxBudget.String())
		}

		// Workspace monthly budget circuit breaker (handling month rollover).
		if periodRolloverDue {
			// Serialize rollover per workspace and capture the closed period before
			// resetting the accumulator. A concurrent settlement may have already
			// advanced the period, so re-check under the row lock.
			var currentStart, oldStart time.Time
			var oldSpent pgtype.Numeric
			lockErr := tx.QueryRow(ctx, `
				SELECT date_trunc('month', now()), budget_period_start, budget_period_spent_usd
				FROM workspaces
				WHERE id = $1
				FOR UPDATE`,
				wsID,
			).Scan(&currentStart, &oldStart, &oldSpent)
			if lockErr != nil && !errors.Is(lockErr, pgx.ErrNoRows) {
				return lockErr
			}
			if lockErr == nil {
				if currentStart.After(oldStart) {
					if err := captureClosedBudgetPeriod(ctx, tx, wsID, oldStart, currentStart, oldSpent); err != nil {
						return err
					}
					err := tx.QueryRow(ctx, `
						UPDATE workspaces
						SET budget_period_spent_usd = 0.000000,
						    budget_period_start     = $2
						WHERE id = $1
						  AND budget_period_start = $3
						RETURNING budget_period_spent_usd`,
						wsID, currentStart, oldStart,
					).Scan(&wsPeriodSpentNum)
					if errors.Is(err, pgx.ErrNoRows) {
						err = tx.QueryRow(ctx, `
							SELECT budget_period_spent_usd FROM workspaces WHERE id = $1`,
							wsID,
						).Scan(&wsPeriodSpentNum)
					}
					if err != nil {
						return err
					}
				} else {
					wsPeriodSpentNum = oldSpent
				}
			}
		}
		if wsMonthlyBudgetNum.Valid {
			monthlyLimit, err := protocol.FromPGNumeric(wsMonthlyBudgetNum)
			if err != nil {
				return err
			}
			periodSpent, err := protocol.FromPGNumeric(wsPeriodSpentNum)
			if err != nil {
				return err
			}
			if periodSpent >= monthlyLimit {
				return fmt.Errorf("%w: period_spent=%s monthly_limit=%s", ErrWorkspaceBudgetExceeded, periodSpent.String(), monthlyLimit.String())
			}
		}

		targetModelID := agentModelID
		if modelOverrideID != nil {
			targetModelID = *modelOverrideID
		}
		if params.RequestedModelID != nil {
			targetModelID = *params.RequestedModelID
		}

		primary, err := loadModelCandidateTx(ctx, tx, wsID, targetModelID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// An explicitly requested/agent-configured model that is
				// missing or disabled must not silently fall back to an
				// unrelated model.
				return ErrModelUnavailable
			}
			return err
		}

		allEnabled, err := listEnabledModelCandidatesTx(ctx, tx, wsID)
		if err != nil {
			return err
		}

		out.Candidates = SelectCandidateChain(primary, allEnabled, params.RequiredCaps)
		if len(out.Candidates) == 0 {
			return ErrModelUnavailable
		}
		out.SelectedModelCode = out.Candidates[0].ModelCode

		var actorDeviceID *uuid.UUID
		if effectiveScope.DeviceID != nil {
			actorDeviceID = effectiveScope.DeviceID
		} else {
			actorDeviceID = sessionDeviceID
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (
			    id, session_id, workspace_id, parent_id, device_id, model_id,
			    role, status, token_usage, cost_usd, created_by_user_id
			) VALUES (
			    $1, $2, $3, $4, $5, $6,
			    'assistant', 'streaming', '{}'::jsonb, 0.000000, $7
			)
			ON CONFLICT (id) DO UPDATE SET
			    model_id = COALESCE(EXCLUDED.model_id, messages.model_id)`,
			params.MessageID,
			params.SessionID,
			wsID,
			params.ParentMessageID,
			actorDeviceID,
			out.Candidates[0].ModelID,
			effectiveScope.UserID,
		); err != nil {
			return fmt.Errorf("llmgw: insert streaming message: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func loadModelCandidateTx(ctx context.Context, tx pgx.Tx, workspaceID, modelID uuid.UUID) (*ModelCandidate, error) {
	var (
		c          ModelCandidate
		pricingRaw []byte
		mEnabled   bool
		pEnabled   bool
	)
	err := tx.QueryRow(ctx, `
		SELECT
		    m.id, m.provider_id, m.model_code, m.display_name, m.context_window,
		    m.max_output_tokens, m.capabilities, m.pricing_per_1m, m.is_enabled,
		    p.name, p.provider_type, p.base_url, p.secret_id, p.device_endpoint_id,
		    p.extra_headers, p.is_enabled
		FROM models m
		JOIN model_providers p ON p.id = m.provider_id
		WHERE m.id = $1
		  AND (m.workspace_id IS NULL OR m.workspace_id = $2)`, modelID, workspaceID,
	).Scan(
		&c.ModelID, &c.ProviderID, &c.ModelCode, &c.DisplayName, &c.ContextWindow,
		&c.MaxOutputTokens, &c.CapabilitiesJSON, &pricingRaw, &mEnabled,
		&c.ProviderName, &c.ProviderType, &c.BaseURL, &c.SecretID, &c.DeviceEndpointID,
		&c.ExtraHeadersJSON, &pEnabled,
	)
	if err != nil {
		return nil, err
	}
	if !mEnabled || !pEnabled {
		return nil, pgx.ErrNoRows
	}
	pricing, err := decodePricingJSON(pricingRaw)
	if err != nil {
		return nil, err
	}
	c.Pricing = pricing
	return &c, nil
}

func listEnabledModelCandidatesTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) ([]ModelCandidate, error) {
	rows, err := tx.Query(ctx, `
		SELECT
		    m.id, m.provider_id, m.model_code, m.display_name, m.context_window,
		    m.max_output_tokens, m.capabilities, m.pricing_per_1m,
		    p.name, p.provider_type, p.base_url, p.secret_id, p.device_endpoint_id,
		    p.extra_headers
		FROM models m
		JOIN model_providers p ON p.id = m.provider_id
		WHERE m.is_enabled = true
		  AND p.is_enabled = true
		  AND (m.workspace_id IS NULL OR m.workspace_id = $1)
		ORDER BY m.created_at ASC, m.id ASC`, workspaceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ModelCandidate
	for rows.Next() {
		var (
			c          ModelCandidate
			pricingRaw []byte
		)
		if err := rows.Scan(
			&c.ModelID, &c.ProviderID, &c.ModelCode, &c.DisplayName, &c.ContextWindow,
			&c.MaxOutputTokens, &c.CapabilitiesJSON, &pricingRaw,
			&c.ProviderName, &c.ProviderType, &c.BaseURL, &c.SecretID, &c.DeviceEndpointID,
			&c.ExtraHeadersJSON,
		); err != nil {
			return nil, err
		}
		pricing, err := decodePricingJSON(pricingRaw)
		if err != nil {
			return nil, err
		}
		c.Pricing = pricing
		out = append(out, c)
	}
	return out, rows.Err()
}

func decodePricingJSON(raw []byte) (modelcatalog.ModelPricingMicros, error) {
	pb, err := modelcatalog.DecodePricingJSON(raw)
	if err != nil {
		return modelcatalog.ModelPricingMicros{}, err
	}
	return modelcatalog.ParseModelPricing(pb)
}

func protoToChatRequest(req *hubv1.StreamChatRequest) chat.ChatRequest {
	var tempPtr *float64
	if req.Temperature != nil {
		t := *req.Temperature
		tempPtr = &t
	}

	msgs := make([]chat.ChatMessage, 0, len(req.GetMessages()))
	for _, pm := range req.GetMessages() {
		role := protoRoleToString(pm.GetRole())
		blocks := make([]chat.ChatBlock, 0, len(pm.GetBlocks()))
		for _, pb := range pm.GetBlocks() {
			blocks = append(blocks, chat.ChatBlock{
				Type:             protoBlockType(pb.GetBlockType()),
				Text:             pb.GetText(),
				Thinking:         pb.GetThinking(),
				Signature:        pb.GetSignature(),
				ThoughtSignature: pb.GetThoughtSignature(),
				ToolCallID:       pb.GetToolCallId(),
				ToolName:         pb.GetToolName(),
				ArgumentsJSON:    pb.GetArgumentsJson(),
				ResultJSON:       pb.GetResultJson(),
				IsError:          pb.GetIsError(),
				AttachmentID:     pb.GetAttachmentId(),
			})
		}
		msgs = append(msgs, chat.ChatMessage{Role: role, Blocks: blocks})
	}

	tools := make([]chat.ToolDefinition, 0, len(req.GetTools()))
	for _, pt := range req.GetTools() {
		tools = append(tools, chat.ToolDefinition{
			Name:            pt.GetName(),
			Description:     pt.GetDescription(),
			InputSchemaJSON: []byte(pt.GetInputSchemaJson()),
		})
	}

	return chat.ChatRequest{
		SystemPrompt:         req.GetSystemPrompt(),
		Messages:             msgs,
		Tools:                tools,
		Temperature:          tempPtr,
		MaxOutputTokens:      req.GetMaxOutputTokens(),
		EnablePromptCache:    req.GetEnablePromptCache(),
		EnableThinking:       req.GetEnableThinking(),
		ThinkingBudgetTokens: req.GetThinkingBudgetTokens(),
	}
}

func protoRoleToString(r hubv1.MessageRole) string {
	switch r {
	case hubv1.MessageRole_MESSAGE_ROLE_SYSTEM:
		return "system"
	case hubv1.MessageRole_MESSAGE_ROLE_USER:
		return "user"
	case hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT:
		return "assistant"
	case hubv1.MessageRole_MESSAGE_ROLE_TOOL:
		return "tool"
	default:
		return "user"
	}
}

func protoBlockType(bt hubv1.BlockType) protocol.BlockType {
	switch bt {
	case hubv1.BlockType_BLOCK_TYPE_TEXT:
		return protocol.BlockTypeText
	case hubv1.BlockType_BLOCK_TYPE_THINKING:
		return protocol.BlockTypeThinking
	case hubv1.BlockType_BLOCK_TYPE_TOOL_USE:
		return protocol.BlockTypeToolUse
	case hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
		return protocol.BlockTypeToolResult
	case hubv1.BlockType_BLOCK_TYPE_ATTACHMENT:
		return protocol.BlockTypeAttachment
	default:
		return protocol.BlockTypeText
	}
}

func shouldTripBreaker(err error) bool {
	if err == nil {
		return false
	}
	var pe *chat.ProviderError
	if errors.As(err, &pe) {
		return pe.Retryable || pe.StatusCode >= 500 || pe.StatusCode == 0
	}
	return !errors.Is(err, context.Canceled)
}

func toConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	switch {
	case errors.Is(err, db.ErrMissingPrincipal), errors.Is(err, db.ErrMissingWorkspaceID), errors.Is(err, db.ErrNilUUID):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, ErrSessionNotFound), errors.Is(err, ErrMessageNotFound),
		errors.Is(err, chat.ErrAttachmentNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrSessionBudgetExceeded), errors.Is(err, ErrWorkspaceBudgetExceeded),
		errors.Is(err, chat.ErrAttachmentTooLarge):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, ErrSessionTerminal), errors.Is(err, ErrWorkspaceInactive),
		errors.Is(err, ErrStaleFencingToken), errors.Is(err, ErrModelUnavailable),
		errors.Is(err, ErrMessageInFlight),
		errors.Is(err, ErrEndpointUnavailable), errors.Is(err, ErrSettlementFailed),
		errors.Is(err, chat.ErrAttachmentUnavailable), errors.Is(err, chat.ErrUnsupportedAttachment):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, chat.ErrAttachmentInvalid), errors.Is(err, chat.ErrInvalidRequest):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	default:
		var pe *chat.ProviderError
		if errors.As(err, &pe) {
			if pe.StatusCode == http.StatusTooManyRequests {
				return connect.NewError(connect.CodeResourceExhausted, err)
			}
			if pe.StatusCode >= 400 && pe.StatusCode < 500 {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			return connect.NewError(connect.CodeUnavailable, err)
		}
		return connect.NewError(connect.CodeInternal, err)
	}
}
