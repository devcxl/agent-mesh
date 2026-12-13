package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/builtin"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Builtin keys registered through builtin.Executor.RegisterHandler.
const (
	BuiltinKeyMemorySearch = "memory_search"
	BuiltinKeyMemoryWrite  = "memory_write"
)

// ServiceConfig configures the memory builtin handlers.
type ServiceConfig struct {
	Retriever *Retriever
	Writer    *Writer
	Redactor  *protocol.Redactor
	Embedder  Embedder
	Now       func() time.Time
}

// Service implements the memory_search and memory_write builtin handlers. Both
// execute inside the builtin executor's RLS-scoped transaction.
type Service struct {
	retriever *Retriever
	writer    *Writer
	redactor  *protocol.Redactor
	embedder  Embedder
	now       func() time.Time
}

// NewService builds a Service with safe defaults.
func NewService(cfg ServiceConfig) *Service {
	retriever := cfg.Retriever
	if retriever == nil {
		retriever = NewRetriever(DefaultRRFK)
	}
	writer := cfg.Writer
	if writer == nil {
		writer = NewWriter()
	}
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = protocol.DefaultRedactor
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Service{retriever: retriever, writer: writer, redactor: redactor, embedder: cfg.Embedder, now: now}
}

// Register wires memory_search and memory_write into an existing builtin executor.
// The shared package is never edited; consolidation calls this hook.
func Register(exec *builtin.Executor) {
	RegisterWithConfig(exec, ServiceConfig{})
}

// RegisterWithConfig is Register with explicit dependencies (tests/consolidation).
func RegisterWithConfig(exec *builtin.Executor, cfg ServiceConfig) {
	if exec == nil {
		return
	}
	svc := NewService(cfg)
	exec.RegisterHandler(BuiltinKeyMemorySearch, builtin.HandlerFunc(svc.handleSearch))
	exec.RegisterHandler(BuiltinKeyMemoryWrite, builtin.HandlerFunc(svc.handleWrite))
}

type searchArgs struct {
	Query              string    `json:"query"`
	Limit              int32     `json:"limit"`
	MemoryTypes        []string  `json:"memory_types"`
	MinImportance      int16     `json:"min_importance"`
	ExcludeGlobal      bool      `json:"exclude_global"`
	Embedding          []float32 `json:"embedding"`
	EmbeddingModelID   string    `json:"embedding_model_id"`
	EmbeddingModelCode string    `json:"embedding_model_code"`
}

type searchHitJSON struct {
	MemoryID    string  `json:"memory_id"`
	WorkspaceID *string `json:"workspace_id,omitempty"`
	Global      bool    `json:"global"`
	MemoryType  string  `json:"memory_type"`
	Content     string  `json:"content"`
	TrustLevel  string  `json:"trust_level"`
	Importance  int16   `json:"importance"`
	Confidence  float32 `json:"confidence"`
	VectorScore float64 `json:"vector_score"`
	TextScore   float64 `json:"text_score"`
	RRFScore    float64 `json:"rrf_score"`
	VectorRank  int     `json:"vector_rank,omitempty"`
	TextRank    int     `json:"text_rank,omitempty"`
}

type searchResponse struct {
	Hits               []searchHitJSON `json:"hits"`
	Count              int             `json:"count"`
	RRFK               int             `json:"rrf_k"`
	VectorCandidates   int             `json:"vector_candidates"`
	TextCandidates     int             `json:"text_candidates"`
	EmbeddingModelCode string          `json:"embedding_model_code,omitempty"`
	// SearchMode is HYBRID when a query vector was used and TEXT otherwise.
	SearchMode string `json:"search_mode"`
	// DegradedReason is present only when a configured embedder failed and the
	// search fell back to text. It is redacted and bounded.
	DegradedReason string `json:"degraded_reason,omitempty"`
}

func (s *Service) handleSearch(ctx context.Context, hctx builtin.HandlerContext, argsJSON json.RawMessage) (builtin.HandlerResult, error) {
	if hctx.Tx == nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeFailedPrecondition, ErrNilTx)
	}
	if hctx.WorkspaceID == uuid.Nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeUnauthenticated, db.ErrMissingWorkspaceID)
	}
	var args searchArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	for _, memoryType := range args.MemoryTypes {
		if !ValidMemoryType(memoryType) {
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("%w: unknown memory_type %q", ErrInvalidInput, memoryType))
		}
	}
	if args.MinImportance < 0 || args.MinImportance > 10 {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("%w: min_importance must be between 1 and 10", ErrInvalidInput))
	}
	limit := int(args.Limit)
	if limit <= 0 {
		limit = 10
	}

	queryText := strings.TrimSpace(args.Query)
	if queryText != "" {
		queryText, _ = s.redactor.RedactText(queryText)
		queryText = strings.TrimSpace(queryText)
	}

	req := SearchRequest{
		WorkspaceID:   hctx.WorkspaceID,
		QueryText:     queryText,
		Limit:         limit,
		MemoryTypes:   args.MemoryTypes,
		MinImportance: args.MinImportance,
		ExcludeGlobal: args.ExcludeGlobal,
	}
	searchMode := "TEXT"
	degradedReason := ""
	if len(args.Embedding) > 0 {
		modelID, err := uuid.Parse(strings.TrimSpace(args.EmbeddingModelID))
		if err != nil || modelID == uuid.Nil {
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, ErrEmbeddingBindingMissing)
		}
		code := strings.TrimSpace(args.EmbeddingModelCode)
		if code == "" {
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, ErrEmbeddingBindingMissing)
		}
		if _, err := db.New(hctx.Tx).MemoryEmbeddingModelByCode(ctx, db.MemoryEmbeddingModelByCodeParams{
			ID:        uuidToPG(modelID),
			ModelCode: code,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, ErrEmbeddingBindingUnknown)
			}
			return builtin.HandlerResult{}, err
		}
		req.QueryEmbedding = args.Embedding
		req.EmbeddingModelID = modelID
		req.EmbeddingModelCode = code
		searchMode = "HYBRID"
	} else if s.embedder != nil && queryText != "" {
		// Server-side query embedding keeps callers from having to know the
		// embedding model. A failure degrades to text-only and never fails search.
		embedCtx, cancel := context.WithTimeout(ctx, DefaultQueryEmbeddingTimeout)
		queryEmbedding, embedErr := EmbedQuery(embedCtx, s.embedder, queryText)
		cancel()
		if embedErr != nil {
			degradedReason = "query embedding unavailable: " + RedactEmbeddingError(embedErr)
		} else {
			req.QueryEmbedding = queryEmbedding.Vector
			req.EmbeddingModelID = queryEmbedding.ModelID
			req.EmbeddingModelCode = queryEmbedding.ModelCode
			searchMode = "HYBRID"
		}
	}

	result, err := s.retriever.SearchTx(ctx, hctx.Tx, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrEmptyQuery),
			errors.Is(err, ErrEmbeddingBindingMissing),
			errors.Is(err, ErrEmbeddingDimensions),
			errors.Is(err, ErrInvalidInput):
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
		default:
			return builtin.HandlerResult{}, err
		}
	}

	resp := searchResponse{
		Hits:               make([]searchHitJSON, 0, len(result.Hits)),
		Count:              len(result.Hits),
		RRFK:               result.RRFK,
		VectorCandidates:   result.VectorCandidates,
		TextCandidates:     result.TextCandidates,
		EmbeddingModelCode: result.EmbeddingModelCode,
		SearchMode:         searchMode,
		DegradedReason:     degradedReason,
	}
	for _, hit := range result.Hits {
		item := searchHitJSON{
			MemoryID:    hit.MemoryID.String(),
			WorkspaceID: workspaceString(hit.WorkspaceID),
			Global:      hit.Global,
			MemoryType:  hit.MemoryType,
			Content:     hit.Content,
			TrustLevel:  hit.TrustLevel,
			Importance:  hit.Importance,
			Confidence:  hit.Confidence,
			VectorScore: hit.VectorScore,
			TextScore:   hit.TextScore,
			RRFScore:    hit.RRFScore,
			VectorRank:  hit.VectorRank,
			TextRank:    hit.TextRank,
		}
		resp.Hits = append(resp.Hits, item)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return builtin.HandlerResult{}, err
	}
	return builtin.HandlerResult{ResultJSON: raw}, nil
}

type writeArgs struct {
	// WorkspaceID is raw so an explicit JSON null (global scope) can be denied
	// instead of being mistaken for "absent, use caller workspace".
	WorkspaceID        json.RawMessage `json:"workspace_id"`
	Content            string          `json:"content"`
	MemoryType         string          `json:"memory_type"`
	Importance         *int16          `json:"importance"`
	Confidence         *float32        `json:"confidence"`
	TrustLevel         string          `json:"trust_level"`
	Metadata           json.RawMessage `json:"metadata"`
	SupersedeIDs       []string        `json:"supersede_ids"`
	Embedding          []float32       `json:"embedding"`
	EmbeddingModelID   string          `json:"embedding_model_id"`
	EmbeddingModelCode string          `json:"embedding_model_code"`
	ExpiresAt          *time.Time      `json:"expires_at"`
	SourceMessageID    string          `json:"source_message_id"`
}

type writeResponse struct {
	MemoryID        string   `json:"memory_id"`
	TrustLevel      string   `json:"trust_level"`
	TrustDowngraded bool     `json:"trust_downgraded"`
	Superseded      []string `json:"superseded_memory_ids"`
}

func (s *Service) handleWrite(ctx context.Context, hctx builtin.HandlerContext, argsJSON json.RawMessage) (builtin.HandlerResult, error) {
	if hctx.Tx == nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeFailedPrecondition, ErrNilTx)
	}
	if hctx.WorkspaceID == uuid.Nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeUnauthenticated, db.ErrMissingWorkspaceID)
	}
	var args writeArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	workspaceID, err := resolveWriteWorkspace(args.WorkspaceID, hctx.WorkspaceID)
	if err != nil {
		return builtin.HandlerResult{}, connect.NewError(connect.CodePermissionDenied, err)
	}

	req := WriteRequest{
		WorkspaceID:        workspaceID,
		AgentID:            agentIDPtr(hctx.AgentID),
		SessionID:          sessionIDPtr(hctx.SessionID),
		MemoryType:         strings.TrimSpace(args.MemoryType),
		Content:            args.Content,
		TrustLevel:         strings.TrimSpace(args.TrustLevel),
		Metadata:           []byte(args.Metadata),
		Embedding:          args.Embedding,
		EmbeddingModelCode: strings.TrimSpace(args.EmbeddingModelCode),
		ExpiresAt:          args.ExpiresAt,
		CallerCanVerify:    hctx.Scope.UserID != nil,
	}
	if args.Importance != nil {
		req.Importance = *args.Importance
	}
	if args.Confidence != nil {
		req.Confidence = *args.Confidence
	}
	if raw := strings.TrimSpace(args.EmbeddingModelID); raw != "" {
		modelID, parseErr := uuid.Parse(raw)
		if parseErr != nil || modelID == uuid.Nil {
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, ErrEmbeddingBindingMissing)
		}
		req.EmbeddingModelID = &modelID
	}
	if raw := strings.TrimSpace(args.SourceMessageID); raw != "" {
		messageID, parseErr := uuid.Parse(raw)
		if parseErr != nil || messageID == uuid.Nil {
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("%w: invalid source_message_id", ErrInvalidInput))
		}
		req.SourceMessageID = &messageID
	}
	for _, raw := range args.SupersedeIDs {
		id, parseErr := uuid.Parse(strings.TrimSpace(raw))
		if parseErr != nil || id == uuid.Nil {
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("%w: invalid supersede_ids entry", ErrInvalidInput))
		}
		req.SupersedeIDs = append(req.SupersedeIDs, id)
	}

	result, err := s.writer.Write(ctx, hctx.Tx, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrGlobalMemoryWriteDenied),
			errors.Is(err, ErrWorkspaceMismatch),
			errors.Is(err, ErrSupersedeTargetNotFound):
			return builtin.HandlerResult{}, connect.NewError(connect.CodePermissionDenied, err)
		case errors.Is(err, ErrInvalidInput),
			errors.Is(err, ErrEmbeddingBindingMissing),
			errors.Is(err, ErrEmbeddingBindingUnknown),
			errors.Is(err, ErrEmbeddingDimensions):
			return builtin.HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
		default:
			return builtin.HandlerResult{}, err
		}
	}

	resp := writeResponse{
		MemoryID:        result.MemoryID.String(),
		TrustLevel:      result.TrustLevel,
		TrustDowngraded: result.TrustDowngraded,
		Superseded:      make([]string, 0, len(result.Superseded)),
	}
	for _, id := range result.Superseded {
		resp.Superseded = append(resp.Superseded, id.String())
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return builtin.HandlerResult{}, err
	}
	return builtin.HandlerResult{ResultJSON: raw}, nil
}

// resolveWriteWorkspace rejects global-scope writes and cross-workspace targets.
func resolveWriteWorkspace(raw json.RawMessage, callerWorkspace uuid.UUID) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return callerWorkspace, nil
	}
	if trimmed == "null" {
		return uuid.Nil, ErrGlobalMemoryWriteDenied
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return uuid.Nil, fmt.Errorf("%w: workspace_id must be a UUID string or null", ErrInvalidInput)
	}
	if strings.TrimSpace(value) == "" {
		return uuid.Nil, ErrGlobalMemoryWriteDenied
	}
	parsed, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%w: invalid workspace_id", ErrInvalidInput)
	}
	if parsed != callerWorkspace {
		return uuid.Nil, ErrWorkspaceMismatch
	}
	return parsed, nil
}

func workspaceString(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	out := id.String()
	return &out
}

func agentIDPtr(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func sessionIDPtr(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
