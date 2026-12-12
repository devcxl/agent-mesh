package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/devcxl/agent-mesh/internal/db"
)

// DefaultRRFK is the standard Reciprocal Rank Fusion constant.
const DefaultRRFK = 60

// MinCandidatePool is the minimum candidate fetch width before fusion/filtering.
const MinCandidatePool = 40

// MaxCandidatePool bounds over-fetching regardless of the requested page size.
const MaxCandidatePool = 200

// VectorQuery describes one HNSW cosine lookup.
type VectorQuery struct {
	WorkspaceID uuid.UUID
	Embedding   []float32
	ModelID     uuid.UUID
	ModelCode   string
	Limit       int
	// Filters are pushed into SQL before LIMIT so over-fetching cannot hide
	// matching rows behind filtered-out candidates.
	MemoryTypes   []string
	TrustLevels   []string
	MinImportance int16
	ExcludeGlobal bool
}

// TextQuery describes one pg_trgm lookup.
type TextQuery struct {
	WorkspaceID   uuid.UUID
	Text          string
	Limit         int
	MemoryTypes   []string
	TrustLevels   []string
	MinImportance int16
	ExcludeGlobal bool
}

// VectorCandidate is a single HNSW hit before fusion.
type VectorCandidate struct {
	MemoryID    uuid.UUID
	WorkspaceID *uuid.UUID
	MemoryType  string
	Content     string
	TrustLevel  string
	Importance  int16
	Confidence  float32
	Score       float64
}

// TextCandidate is a single pg_trgm hit before fusion.
type TextCandidate struct {
	MemoryID    uuid.UUID
	WorkspaceID *uuid.UUID
	MemoryType  string
	Content     string
	TrustLevel  string
	Importance  int16
	Confidence  float32
	Score       float64
}

// CandidateSource produces ranked candidates. The default implementation reads
// from a caller-provided pgx.Tx so RLS scope is inherited from the builtin handler.
type CandidateSource interface {
	VectorCandidates(ctx context.Context, query VectorQuery) ([]VectorCandidate, error)
	TextCandidates(ctx context.Context, query TextQuery) ([]TextCandidate, error)
}

// TxCandidateSource executes hybrid candidate queries on an existing transaction.
type TxCandidateSource struct {
	q *db.Queries
}

// NewTxCandidateSource wraps tx in a CandidateSource.
func NewTxCandidateSource(tx pgx.Tx) (*TxCandidateSource, error) {
	if tx == nil {
		return nil, ErrNilTx
	}
	return &TxCandidateSource{q: db.New(tx)}, nil
}

// VectorCandidates runs the HNSW cosine query with strict model binding.
func (s *TxCandidateSource) VectorCandidates(ctx context.Context, query VectorQuery) ([]VectorCandidate, error) {
	if query.WorkspaceID == uuid.Nil {
		return nil, fmt.Errorf("%w: workspace_id is required", ErrInvalidInput)
	}
	if len(query.Embedding) != EmbeddingDimensions {
		return nil, fmt.Errorf("%w: got %d", ErrEmbeddingDimensions, len(query.Embedding))
	}
	if query.ModelID == uuid.Nil || strings.TrimSpace(query.ModelCode) == "" {
		return nil, ErrEmbeddingBindingMissing
	}
	rows, err := s.q.MemorySearchVectorCandidates(ctx, db.MemorySearchVectorCandidatesParams{
		QueryEmbedding:     pgvector.NewVector(query.Embedding),
		EmbeddingModelID:   uuidToPG(query.ModelID),
		EmbeddingModelCode: query.ModelCode,
		WorkspaceID:        uuidToPG(query.WorkspaceID),
		MemoryTypes:        query.MemoryTypes,
		TrustLevels:        query.TrustLevels,
		MinImportance:      query.MinImportance,
		ExcludeGlobal:      query.ExcludeGlobal,
		LimitCount:         int32(query.Limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]VectorCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, VectorCandidate{
			MemoryID:    pgToUUID(row.ID),
			WorkspaceID: pgToUUIDPtr(row.WorkspaceID),
			MemoryType:  row.MemoryType,
			Content:     row.Content,
			TrustLevel:  row.TrustLevel,
			Importance:  row.Importance,
			Confidence:  row.Confidence,
			Score:       float64(row.VectorScore),
		})
	}
	return out, nil
}

// TextCandidates runs the pg_trgm similarity query.
func (s *TxCandidateSource) TextCandidates(ctx context.Context, query TextQuery) ([]TextCandidate, error) {
	text := strings.TrimSpace(query.Text)
	if text == "" {
		return nil, fmt.Errorf("%w: query text is empty", ErrInvalidInput)
	}
	rows, err := s.q.MemorySearchTextCandidates(ctx, db.MemorySearchTextCandidatesParams{
		QueryText:     text,
		WorkspaceID:   uuidToPG(query.WorkspaceID),
		MemoryTypes:   query.MemoryTypes,
		TrustLevels:   query.TrustLevels,
		MinImportance: query.MinImportance,
		ExcludeGlobal: query.ExcludeGlobal,
		LimitCount:    int32(query.Limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]TextCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, TextCandidate{
			MemoryID:    pgToUUID(row.ID),
			WorkspaceID: pgToUUIDPtr(row.WorkspaceID),
			MemoryType:  row.MemoryType,
			Content:     row.Content,
			TrustLevel:  row.TrustLevel,
			Importance:  row.Importance,
			Confidence:  row.Confidence,
			Score:       float64(row.TextScore),
		})
	}
	return out, nil
}

// SearchRequest is a hybrid memory retrieval request.
type SearchRequest struct {
	WorkspaceID        uuid.UUID
	QueryText          string
	QueryEmbedding     []float32
	EmbeddingModelID   uuid.UUID
	EmbeddingModelCode string
	Limit              int
	MemoryTypes        []string
	TrustLevels        []string
	MinImportance      int16
	ExcludeGlobal      bool
	// CandidateLimit overrides the per-modality fetch width (0 = auto).
	CandidateLimit int
}

// Hit is one fused retrieval result with its scoring breakdown.
type Hit struct {
	MemoryID    uuid.UUID
	WorkspaceID *uuid.UUID
	Global      bool
	MemoryType  string
	Content     string
	TrustLevel  string
	Importance  int16
	Confidence  float32
	VectorScore float64
	TextScore   float64
	RRFScore    float64
	VectorRank  int
	TextRank    int
}

// SearchResult bundles fused hits and diagnostic counts.
type SearchResult struct {
	Hits               []Hit
	VectorCandidates   int
	TextCandidates     int
	RRFK               int
	EmbeddingModelCode string
}

// Retriever fuses HNSW cosine and pg_trgm candidates with Reciprocal Rank Fusion.
type Retriever struct {
	RRFK int
}

// NewRetriever builds a Retriever; zero config uses the standard RRF k=60.
func NewRetriever(rrfK int) *Retriever {
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}
	return &Retriever{RRFK: rrfK}
}

// SearchTx runs hybrid retrieval inside tx, first pinning
// hnsw.iterative_scan = relaxed_order so workspace/global predicates do not
// collapse HNSW recall.
func (r *Retriever) SearchTx(ctx context.Context, tx pgx.Tx, req SearchRequest) (*SearchResult, error) {
	if tx == nil {
		return nil, ErrNilTx
	}
	if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = relaxed_order`); err != nil {
		return nil, fmt.Errorf("memory: enable hnsw iterative scan: %w", err)
	}
	source, err := NewTxCandidateSource(tx)
	if err != nil {
		return nil, err
	}
	return r.Search(ctx, source, req)
}

// Search runs retrieval against an arbitrary CandidateSource (used by unit tests).
func (r *Retriever) Search(ctx context.Context, source CandidateSource, req SearchRequest) (*SearchResult, error) {
	if source == nil {
		return nil, fmt.Errorf("%w: candidate source is required", ErrInvalidInput)
	}
	if req.WorkspaceID == uuid.Nil {
		return nil, fmt.Errorf("%w: workspace_id is required", ErrInvalidInput)
	}
	text := strings.TrimSpace(req.QueryText)
	hasEmbedding := len(req.QueryEmbedding) > 0
	if text == "" && !hasEmbedding {
		return nil, ErrEmptyQuery
	}
	if utf8.RuneCountInString(text) > MaxQueryRunes {
		return nil, fmt.Errorf("%w: query text exceeds %d characters", ErrInvalidInput, MaxQueryRunes)
	}
	if hasEmbedding {
		if req.EmbeddingModelID == uuid.Nil || strings.TrimSpace(req.EmbeddingModelCode) == "" {
			return nil, ErrEmbeddingBindingMissing
		}
		if len(req.QueryEmbedding) != EmbeddingDimensions {
			return nil, fmt.Errorf("%w: got %d", ErrEmbeddingDimensions, len(req.QueryEmbedding))
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	pool := req.CandidateLimit
	if pool <= 0 {
		pool = limit * 4
		if pool < MinCandidatePool {
			pool = MinCandidatePool
		}
	}
	if pool > MaxCandidatePool {
		pool = MaxCandidatePool
	}

	result := &SearchResult{RRFK: r.rrfK(), EmbeddingModelCode: req.EmbeddingModelCode}
	var vectorHits []VectorCandidate
	var textHits []TextCandidate
	if hasEmbedding {
		hits, err := source.VectorCandidates(ctx, VectorQuery{
			WorkspaceID:   req.WorkspaceID,
			Embedding:     req.QueryEmbedding,
			ModelID:       req.EmbeddingModelID,
			ModelCode:     req.EmbeddingModelCode,
			Limit:         pool,
			MemoryTypes:   req.MemoryTypes,
			TrustLevels:   req.TrustLevels,
			MinImportance: req.MinImportance,
			ExcludeGlobal: req.ExcludeGlobal,
		})
		if err != nil {
			return nil, err
		}
		vectorHits = hits
		result.VectorCandidates = len(hits)
	}
	if text != "" {
		hits, err := source.TextCandidates(ctx, TextQuery{
			WorkspaceID:   req.WorkspaceID,
			Text:          text,
			Limit:         pool,
			MemoryTypes:   req.MemoryTypes,
			TrustLevels:   req.TrustLevels,
			MinImportance: req.MinImportance,
			ExcludeGlobal: req.ExcludeGlobal,
		})
		if err != nil {
			return nil, err
		}
		textHits = hits
		result.TextCandidates = len(hits)
	}

	fused := FuseRRF(vectorHits, textHits, r.rrfK(), pool)
	filtered := make([]Hit, 0, len(fused))
	for _, hit := range fused {
		if req.ExcludeGlobal && hit.Global {
			continue
		}
		if !matchesFilters(hit, req) {
			continue
		}
		filtered = append(filtered, hit)
		if len(filtered) >= limit {
			break
		}
	}
	result.Hits = filtered
	return result, nil
}

func (r *Retriever) rrfK() int {
	if r == nil || r.RRFK <= 0 {
		return DefaultRRFK
	}
	return r.RRFK
}

func matchesFilters(hit Hit, req SearchRequest) bool {
	if req.MinImportance > 0 && hit.Importance < req.MinImportance {
		return false
	}
	if len(req.TrustLevels) > 0 {
		matched := false
		for _, level := range req.TrustLevels {
			if hit.TrustLevel == level {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(req.MemoryTypes) == 0 {
		return true
	}
	for _, memoryType := range req.MemoryTypes {
		if hit.MemoryType == memoryType {
			return true
		}
	}
	return false
}

// FuseRRF merges two ranked candidate lists with Reciprocal Rank Fusion:
//
//	score(d) = sum over modalities 1 / (k + rank(d))
//
// Ranks are 1-based and follow the source ordering (HNSW distance / trigram
// similarity). Ties break deterministically by sub-score, importance, then id.
func FuseRRF(vector []VectorCandidate, text []TextCandidate, k, limit int) []Hit {
	if k <= 0 {
		k = DefaultRRFK
	}
	byID := make(map[uuid.UUID]*Hit, len(vector)+len(text))

	upsert := func(id uuid.UUID, workspaceID *uuid.UUID, memoryType, content, trustLevel string, importance int16, confidence float32) *Hit {
		hit, ok := byID[id]
		if !ok {
			hit = &Hit{
				MemoryID:    id,
				WorkspaceID: workspaceID,
				Global:      workspaceID == nil,
				MemoryType:  memoryType,
				Content:     content,
				TrustLevel:  trustLevel,
				Importance:  importance,
				Confidence:  confidence,
			}
			byID[id] = hit
		}
		return hit
	}

	for i, candidate := range vector {
		hit := upsert(candidate.MemoryID, candidate.WorkspaceID, candidate.MemoryType,
			candidate.Content, candidate.TrustLevel, candidate.Importance, candidate.Confidence)
		hit.VectorScore = candidate.Score
		if hit.VectorRank == 0 {
			hit.VectorRank = i + 1
			hit.RRFScore += 1.0 / float64(k+hit.VectorRank)
		}
	}
	for i, candidate := range text {
		hit := upsert(candidate.MemoryID, candidate.WorkspaceID, candidate.MemoryType,
			candidate.Content, candidate.TrustLevel, candidate.Importance, candidate.Confidence)
		hit.TextScore = candidate.Score
		if hit.TextRank == 0 {
			hit.TextRank = i + 1
			hit.RRFScore += 1.0 / float64(k+hit.TextRank)
		}
	}

	out := make([]Hit, 0, len(byID))
	for _, hit := range byID {
		out = append(out, *hit)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.RRFScore != b.RRFScore {
			return a.RRFScore > b.RRFScore
		}
		bestA := a.VectorScore
		if a.TextScore > bestA {
			bestA = a.TextScore
		}
		bestB := b.VectorScore
		if b.TextScore > bestB {
			bestB = b.TextScore
		}
		if bestA != bestB {
			return bestA > bestB
		}
		if a.Importance != b.Importance {
			return a.Importance > b.Importance
		}
		return a.MemoryID.String() < b.MemoryID.String()
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
