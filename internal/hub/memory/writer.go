package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// WriteRequest is a validated, scope-bound memory write (never global).
type WriteRequest struct {
	WorkspaceID        uuid.UUID
	AgentID            *uuid.UUID
	SessionID          *uuid.UUID
	SourceMessageID    *uuid.UUID
	MemoryType         string
	Content            string
	Importance         int16
	Confidence         float32
	TrustLevel         string
	Metadata           []byte
	SupersedeIDs       []uuid.UUID
	Embedding          []float32
	EmbeddingModelID   *uuid.UUID
	EmbeddingModelCode string
	ExpiresAt          *time.Time
	// CallerCanVerify is true only for user-authenticated scopes; devices and
	// agents can never self-assert trust_level = 'verified'.
	CallerCanVerify bool
}

// WriteResult describes the persisted memory and any superseded predecessors.
type WriteResult struct {
	MemoryID        uuid.UUID
	TrustLevel      string
	TrustDowngraded bool
	Superseded      []uuid.UUID
	CreatedAt       time.Time
}

// NormalizeWriteRequest applies defaults, schema validation, and trust clamping.
func NormalizeWriteRequest(req *WriteRequest) error {
	_, err := normalizeWriteRequest(req)
	return err
}

func normalizeWriteRequest(req *WriteRequest) (bool, error) {
	if req == nil {
		return false, fmt.Errorf("%w: request is nil", ErrInvalidInput)
	}
	if req.WorkspaceID == uuid.Nil {
		return false, ErrGlobalMemoryWriteDenied
	}
	req.Content = strings.TrimSpace(req.Content)
	if err := validateContent(req.Content); err != nil {
		return false, err
	}
	if req.MemoryType == "" {
		req.MemoryType = MemoryTypeFact
	}
	if !ValidMemoryType(req.MemoryType) {
		return false, fmt.Errorf("%w: unknown memory_type %q", ErrInvalidInput, req.MemoryType)
	}
	if req.Importance == 0 {
		req.Importance = 5
	}
	if req.Importance < 1 || req.Importance > 10 {
		return false, fmt.Errorf("%w: importance must be between 1 and 10", ErrInvalidInput)
	}
	if req.Confidence == 0 {
		if req.CallerCanVerify {
			req.Confidence = 0.9
		} else {
			req.Confidence = 0.7
		}
	}
	if req.Confidence < 0 || req.Confidence > 1 {
		return false, fmt.Errorf("%w: confidence must be between 0 and 1", ErrInvalidInput)
	}
	if req.TrustLevel == "" {
		req.TrustLevel = defaultTrustLevel(req.CallerCanVerify)
	}
	clamped, downgraded := clampTrustLevel(req.TrustLevel, req.CallerCanVerify)
	if clamped == "" {
		return false, fmt.Errorf("%w: unknown trust_level %q", ErrInvalidInput, req.TrustLevel)
	}
	req.TrustLevel = clamped
	if downgraded {
		req.Metadata = addMetadataFlag(req.Metadata, "trust_downgraded", true)
	}
	req.Metadata = ensureJSON(req.Metadata)
	if len(req.Embedding) > 0 {
		if len(req.Embedding) != EmbeddingDimensions {
			return false, fmt.Errorf("%w: got %d", ErrEmbeddingDimensions, len(req.Embedding))
		}
		if req.EmbeddingModelID == nil || strings.TrimSpace(req.EmbeddingModelCode) == "" {
			return false, ErrEmbeddingBindingMissing
		}
	}
	seen := make(map[uuid.UUID]struct{}, len(req.SupersedeIDs))
	deduped := req.SupersedeIDs[:0]
	for _, id := range req.SupersedeIDs {
		if id == uuid.Nil {
			return false, fmt.Errorf("%w: supersede_ids contains a nil UUID", ErrInvalidInput)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		deduped = append(deduped, id)
	}
	req.SupersedeIDs = deduped
	return downgraded, nil
}

func addMetadataFlag(metadata []byte, key string, value bool) []byte {
	doc := map[string]any{}
	if len(metadata) > 0 {
		_ = json.Unmarshal(metadata, &doc)
	}
	doc[key] = value
	out, err := json.Marshal(doc)
	if err != nil {
		return metadata
	}
	return out
}

// validateSupersede encodes the acyclic chain invariant: a new memory may only
// point at a currently-active predecessor, and never at itself. Because the new
// row is a fresh leaf, active -> fresh is acyclic by construction; 00008's
// trg_memories_no_cycle trigger remains the final database guard.
func validateSupersede(oldID, newID uuid.UUID, active bool) error {
	if oldID == uuid.Nil || newID == uuid.Nil {
		return fmt.Errorf("%w: supersede ids must not be nil", ErrInvalidInput)
	}
	if oldID == newID {
		return fmt.Errorf("%w: cannot supersede itself", ErrInvalidInput)
	}
	if !active {
		return ErrSupersedeTargetNotFound
	}
	return nil
}

// Writer persists memories inside a caller-supplied RLS-scoped transaction.
type Writer struct {
	Redactor *protocol.Redactor
}

// NewWriter builds a Writer using the shared three-exit redactor.
func NewWriter() *Writer {
	return &Writer{Redactor: protocol.DefaultRedactor}
}

// Write inserts the memory, validates model binding, then applies acyclic
// supersedes. Any failure rolls back the whole handler transaction.
func (w *Writer) Write(ctx context.Context, tx pgx.Tx, req WriteRequest) (WriteResult, error) {
	if tx == nil {
		return WriteResult{}, ErrNilTx
	}
	downgraded, err := normalizeWriteRequest(&req)
	if err != nil {
		return WriteResult{}, err
	}
	redactor := w.Redactor
	if redactor == nil {
		redactor = protocol.DefaultRedactor
	}
	content, _ := redactor.RedactText(req.Content)
	content = strings.TrimSpace(content)
	if err := validateContent(content); err != nil {
		return WriteResult{}, err
	}
	metadata, _ := redactor.RedactJSON(req.Metadata)
	metadata = ensureJSON(metadata)

	q := db.New(tx)
	if len(req.Embedding) > 0 {
		if _, err := q.MemoryEmbeddingModelByCode(ctx, db.MemoryEmbeddingModelByCodeParams{
			ID:        uuidPtrToPG(req.EmbeddingModelID),
			ModelCode: req.EmbeddingModelCode,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return WriteResult{}, ErrEmbeddingBindingUnknown
			}
			return WriteResult{}, err
		}
	}
	inserted, err := q.MemoryInsert(ctx, db.MemoryInsertParams{
		WorkspaceID:        uuidToPG(req.WorkspaceID),
		AgentID:            uuidPtrToPG(req.AgentID),
		SourceSessionID:    uuidPtrToPG(req.SessionID),
		SourceMessageID:    uuidPtrToPG(req.SourceMessageID),
		MemoryType:         req.MemoryType,
		Content:            content,
		Embedding:          vectorFor(req.Embedding),
		Importance:         req.Importance,
		Confidence:         req.Confidence,
		Metadata:           metadata,
		EmbeddingModelID:   uuidPtrToPG(req.EmbeddingModelID),
		EmbeddingModelCode: stringPtr(req.EmbeddingModelCode),
		TrustLevel:         req.TrustLevel,
		ExpiresAt:          timePtrToPG(req.ExpiresAt),
	})
	if err != nil {
		return WriteResult{}, err
	}
	newID := pgToUUID(inserted.ID)

	// Externally supplied vectors are durable immediately; rows without a vector
	// stay 'pending' (the default) so a re-embed backfill can fill them.
	if len(req.Embedding) > 0 {
		attempted := time.Now().UTC()
		if _, err := q.MemorySetEmbeddingStatus(ctx, db.MemorySetEmbeddingStatusParams{
			ID:                     uuidToPG(newID),
			EmbeddingStatus:        EmbeddingStatusReady,
			EmbeddingErrorRedacted: "",
			EmbeddingAttemptedAt:   timePtrToPG(&attempted),
		}); err != nil {
			return WriteResult{}, err
		}
	}

	superseded := make([]uuid.UUID, 0, len(req.SupersedeIDs))
	for _, oldID := range req.SupersedeIDs {
		if err := validateSupersede(oldID, newID, true); err != nil {
			return WriteResult{}, err
		}
		if _, err := q.MemoryGetActive(ctx, db.MemoryGetActiveParams{
			ID:          uuidToPG(oldID),
			WorkspaceID: uuidToPG(req.WorkspaceID),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return WriteResult{}, ErrSupersedeTargetNotFound
			}
			return WriteResult{}, err
		}
		updated, err := q.MemorySupersede(ctx, db.MemorySupersedeParams{
			SupersededByID: uuidToPG(newID),
			ID:             uuidToPG(oldID),
			WorkspaceID:    uuidToPG(req.WorkspaceID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return WriteResult{}, ErrSupersedeTargetNotFound
			}
			return WriteResult{}, err
		}
		superseded = append(superseded, pgToUUID(updated.ID))
	}

	result := WriteResult{
		MemoryID:        newID,
		TrustLevel:      inserted.TrustLevel,
		TrustDowngraded: downgraded,
		Superseded:      superseded,
	}
	if inserted.CreatedAt.Valid {
		result.CreatedAt = inserted.CreatedAt.Time
	}
	return result, nil
}
