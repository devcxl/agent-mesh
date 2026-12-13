// Package memory implements long-term memory extraction (Issue #23 / T6.1):
// a durable lease-based extraction queue, trust-aware extraction, acyclic
// supersede chains, and hybrid HNSW + pg_trgm retrieval fused with Reciprocal
// Rank Fusion.
//
// The package never edits the shared builtin executor: it plugs in through
// builtin.Executor.RegisterHandler("memory_search"|"memory_write", ...).
package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pgvector/pgvector-go"
)

// Trust levels assigned to persisted memories (00008 chk_memories_trust_level).
const (
	TrustVerified      = "verified"
	TrustAgentInferred = "agent_inferred"
	TrustUnverified    = "unverified"
)

// Memory types accepted by memories.memory_type (00001 CHECK constraint).
const (
	MemoryTypeFact       = "fact"
	MemoryTypePreference = "preference"
	MemoryTypeEpisodic   = "episodic"
	MemoryTypeProcedural = "procedural"
)

// EmbeddingDimensions is the pgvector(1536) column width declared in 00001.
const EmbeddingDimensions = 1536

// Durable embedding status values (00021 chk_memories_embedding_status).
const (
	EmbeddingStatusPending = "pending"
	EmbeddingStatusReady   = "ready"
	EmbeddingStatusFailed  = "failed"
	EmbeddingStatusSkipped = "skipped"
	EmbeddingStatusStale   = "stale"
)

// MaxQueryRunes bounds retrieval query text to keep trigram/ILIKE scans cheap.
const MaxQueryRunes = 2048

// Queue limits mirrored from claim_memory_extraction_runs / memory_extraction_runs.
const (
	DefaultLeaseSeconds   = 90
	DefaultMaxAttempts    = 3
	DefaultBatchSize      = 5
	MaxBatchSize          = 100
	MinLeaseSeconds       = 1
	MaxLeaseSeconds       = 86400
	MaxWorkerIDLen        = 128
	DefaultReapLimit      = 100
	DefaultExtractionStep = 5 * time.Second
	// DefaultReapInterval bounds how often expired extraction leases are reconciled.
	DefaultReapInterval = 1 * time.Minute
)

// Supersede tuning for extraction-driven conflict resolution.
const (
	DefaultSupersedeThreshold = 0.85
	DefaultMaxSupersedes      = 3
)

var (
	// ErrSessionNotFound indicates the enqueue target session does not exist.
	ErrSessionNotFound = errors.New("memory: session not found")
	// ErrNoSessionMessages indicates a session with no completed messages.
	ErrNoSessionMessages = errors.New("memory: session has no completed messages")
	// ErrInvalidInput indicates a caller-provided value failed validation.
	ErrInvalidInput = errors.New("memory: invalid input")
	// ErrGlobalMemoryWriteDenied blocks non-system writes to workspace_id IS NULL rows.
	ErrGlobalMemoryWriteDenied = errors.New("memory: global memories are read-only for non-system callers")
	// ErrWorkspaceMismatch blocks writes that target another workspace.
	ErrWorkspaceMismatch = errors.New("memory: workspace does not match caller scope")
	// ErrSupersedeTargetNotFound indicates the supersede target is absent or already superseded.
	ErrSupersedeTargetNotFound = errors.New("memory: supersede target not found or already superseded")
	// ErrEmbeddingBindingMissing enforces embedding_model_id + embedding_model_code on write and retrieval.
	ErrEmbeddingBindingMissing = errors.New("memory: embedding_model_id and embedding_model_code are required with an embedding")
	// ErrEmbeddingBindingUnknown rejects model bindings that do not match a registered models row.
	ErrEmbeddingBindingUnknown = errors.New("memory: embedding model binding does not match a models row")
	// ErrEmbeddingDimensions rejects vectors that do not match the VECTOR(1536) column.
	ErrEmbeddingDimensions = errors.New("memory: embedding must have exactly 1536 dimensions")
	// ErrEmptyQuery indicates a retrieval request without text or embedding.
	ErrEmptyQuery = errors.New("memory: query text or embedding is required")
	// ErrNilTx indicates a retrieval/write call without a transaction.
	ErrNilTx = errors.New("memory: database transaction must not be nil")
	// ErrEmbeddingDisabled indicates query embedding was requested without a
	// configured embedding provider.
	ErrEmbeddingDisabled = errors.New("memory: embedding provider is not configured")
)

// ValidTrustLevel reports whether level is one of the three persisted trust levels.
func ValidTrustLevel(level string) bool {
	switch level {
	case TrustVerified, TrustAgentInferred, TrustUnverified:
		return true
	default:
		return false
	}
}

// ValidMemoryType reports whether memoryType is accepted by the schema.
func ValidMemoryType(memoryType string) bool {
	switch memoryType {
	case MemoryTypeFact, MemoryTypePreference, MemoryTypeEpisodic, MemoryTypeProcedural:
		return true
	default:
		return false
	}
}

// defaultTrustLevel picks the trust level a caller may claim without user confirmation.
func defaultTrustLevel(callerCanVerify bool) string {
	if callerCanVerify {
		return TrustVerified
	}
	return TrustAgentInferred
}

// clampTrustLevel prevents devices/agents from self-asserting "verified" rows,
// which is the main Memory Poisoning vector. A device may only downgrade itself.
func clampTrustLevel(requested string, callerCanVerify bool) (string, bool) {
	if !ValidTrustLevel(requested) {
		return "", false
	}
	if requested == TrustVerified && !callerCanVerify {
		return TrustAgentInferred, true
	}
	return requested, false
}

// MessageBlock is a redacted unit of session history handed to an Extractor.
type MessageBlock struct {
	MessageID uuid.UUID
	Role      string
	SeqIndex  int32
	BlockType string
	Content   string
}

// ExtractionInput is the immutable, redacted snapshot an Extractor reasons over.
type ExtractionInput struct {
	RunID         uuid.UUID
	WorkspaceID   uuid.UUID
	SessionID     uuid.UUID
	AgentID       *uuid.UUID
	Blocks        []MessageBlock
	UpToMessageID *uuid.UUID
}

// Candidate is a single memory proposed by an Extractor before persistence.
type Candidate struct {
	MemoryType         string
	Content            string
	Importance         int16
	Confidence         float32
	TrustLevel         string
	Metadata           []byte
	Embedding          []float32
	EmbeddingModelID   *uuid.UUID
	EmbeddingModelCode string
	// EmbeddingStatus/EmbeddingErrorRedacted/EmbeddingAttemptedAt carry the
	// durable outcome of this candidate's embedding attempt (00021).
	EmbeddingStatus        string
	EmbeddingErrorRedacted string
	EmbeddingAttemptedAt   *time.Time
	SourceMessageID        *uuid.UUID
	ExpiresAt              *time.Time
}

// ExtractionResult carries candidates plus optional billing/telemetry fields.
type ExtractionResult struct {
	Candidates []Candidate
	TokenUsage []byte
	CostUSD    string // exact decimal string (6dp), never float64
	ModelID    *uuid.UUID
}

// Extractor turns redacted session history into memory candidates.
type Extractor interface {
	Extract(ctx context.Context, input ExtractionInput) (ExtractionResult, error)
}

// EmbeddingResult is one batch of vectors bound to the model that produced them.
type EmbeddingResult struct {
	Vectors   [][]float32
	ModelID   uuid.UUID
	ModelCode string
}

// Embedder turns memory content into pgvector-compatible embeddings. When no
// embedding model is configured the worker simply persists candidates without
// vectors (text/hybrid retrieval still works).
type Embedder interface {
	Embed(ctx context.Context, texts []string) (EmbeddingResult, error)
}

// ExtractorFunc adapts a function to Extractor.
type ExtractorFunc func(ctx context.Context, input ExtractionInput) (ExtractionResult, error)

// Extract calls f(ctx, input).
func (f ExtractorFunc) Extract(ctx context.Context, input ExtractionInput) (ExtractionResult, error) {
	return f(ctx, input)
}

// ComputeInputHash binds a queue row to the exact session snapshot that will be
// extracted. It is intentionally cheap: the watermark (latest message id) and
// the message count change whenever new completed history arrives, so a new run
// is enqueued while identical inputs dedupe on uq_mem_runs_active_dedup.
func ComputeInputHash(sessionID uuid.UUID, latestMessageID *uuid.UUID, messageCount int64) string {
	h := sha256.New()
	h.Write([]byte(sessionID.String()))
	h.Write([]byte{0})
	if latestMessageID != nil {
		h.Write([]byte(latestMessageID.String()))
	}
	h.Write([]byte{0})
	fmt.Fprintf(h, "%d", messageCount)
	return hex.EncodeToString(h.Sum(nil))
}

// --- PostgreSQL conversion helpers -----------------------------------------

func uuidToPG(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: id != uuid.Nil}
}

func uuidPtrToPG(id *uuid.UUID) pgtype.UUID {
	if id == nil || *id == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

func pgToUUID(v pgtype.UUID) uuid.UUID {
	if !v.Valid {
		return uuid.Nil
	}
	return uuid.UUID(v.Bytes)
}

func pgToUUIDPtr(v pgtype.UUID) *uuid.UUID {
	if !v.Valid {
		return nil
	}
	id := uuid.UUID(v.Bytes)
	return &id
}

func timePtrToPG(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

var decimalPattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]{1,6})?$`)

// costToNumeric converts an exact decimal string into NUMERIC(18,6) without
// ever crossing through float64.
func costToNumeric(cost string) (pgtype.Numeric, error) {
	cost = strings.TrimSpace(cost)
	if cost == "" {
		var n pgtype.Numeric
		return n, n.Scan("0")
	}
	if !decimalPattern.MatchString(cost) {
		return pgtype.Numeric{}, fmt.Errorf("%w: cost_usd %q is not a 6dp decimal", ErrInvalidInput, cost)
	}
	var n pgtype.Numeric
	if err := n.Scan(cost); err != nil {
		return pgtype.Numeric{}, fmt.Errorf("%w: cost_usd: %v", ErrInvalidInput, err)
	}
	return n, nil
}

func ensureJSON(raw []byte) []byte {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return []byte(`{}`)
	}
	if !json.Valid(raw) {
		return []byte(`{}`)
	}
	return raw
}

func vectorFor(embedding []float32) *pgvector.Vector {
	if len(embedding) == 0 {
		return nil
	}
	v := pgvector.NewVector(embedding)
	return &v
}

func validateContent(content string) error {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return fmt.Errorf("%w: content must not be empty", ErrInvalidInput)
	}
	if utf8.RuneCountInString(trimmed) > 8192 {
		return fmt.Errorf("%w: content exceeds 8192 characters", ErrInvalidInput)
	}
	return nil
}
