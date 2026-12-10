package memory

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/db"
)

// SessionSnapshot is the subset of `sessions` the queue needs.
type SessionSnapshot struct {
	ID          uuid.UUID
	WorkspaceID uuid.UUID
	AgentID     uuid.UUID
	Status      string
}

// MessageRef identifies the newest completed message in a session.
type MessageRef struct {
	ID        uuid.UUID
	CreatedAt time.Time
}

// EnqueueParams describes a durable extraction request.
type EnqueueParams struct {
	WorkspaceID   uuid.UUID
	SessionID     uuid.UUID
	UpToMessageID *uuid.UUID
	InputHash     string
	MaxAttempts   int16
}

// ClaimParams mirrors claim_memory_extraction_runs(p_worker_id, p_batch_size, p_lease_seconds).
type ClaimParams struct {
	WorkerID     string
	BatchSize    int
	LeaseSeconds int
}

// HeartbeatParams extends a live claim token's lease.
type HeartbeatParams struct {
	RunID        uuid.UUID
	ClaimToken   uuid.UUID
	LeaseSeconds int
}

// FailParams records a failed attempt; the SQL decides retry vs dead_letter.
type FailParams struct {
	RunID      uuid.UUID
	ClaimToken uuid.UUID
	ErrorCode  string
	Error      string
}

// PersistParams atomically inserts candidates, supersedes conflicts, and
// completes the run under the same claim token.
type PersistParams struct {
	Run                db.MemoryExtractionRun
	WorkspaceID        uuid.UUID
	SessionID          uuid.UUID
	AgentID            *uuid.UUID
	Candidates         []Candidate
	TokenUsage         []byte
	CostUSD            string
	ModelID            *uuid.UUID
	EmbeddingModelID   *uuid.UUID
	EmbeddingModelCode string
	SupersedeThreshold float32
	MaxSupersedes      int
}

// WorkerStore isolates the extraction worker from SQL for unit testing.
type WorkerStore interface {
	SessionSnapshot(ctx context.Context, sessionID uuid.UUID) (SessionSnapshot, error)
	LatestSessionMessage(ctx context.Context, sessionID uuid.UUID) (*MessageRef, error)
	CountSessionMessages(ctx context.Context, sessionID uuid.UUID) (int64, error)
	TerminalSessionsMissingExtraction(ctx context.Context, since time.Time, limit int) ([]uuid.UUID, error)
	EnqueueExtractionRun(ctx context.Context, params EnqueueParams) (*db.MemoryExtractionRun, error)
	ClaimExtractionRuns(ctx context.Context, params ClaimParams) ([]db.MemoryExtractionRun, error)
	HeartbeatExtractionRun(ctx context.Context, params HeartbeatParams) (bool, error)
	FailExtractionRun(ctx context.Context, params FailParams) (*db.MemoryExtractionRun, error)
	ReapExtractionClaims(ctx context.Context, limit int) (int, error)
	LoadExtractionInput(ctx context.Context, run db.MemoryExtractionRun, maxBlocks int) (ExtractionInput, error)
	PersistExtraction(ctx context.Context, params PersistParams) ([]uuid.UUID, error)
}
