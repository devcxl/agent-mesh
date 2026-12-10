package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const defaultFlusherTickInterval = 100 * time.Millisecond

// defaultFlusherIdleTTL bounds how long an inactive message stays in the
// in-memory assembler. A streaming message that stops receiving deltas is
// flushed and evicted after this window so a crashed node cannot leak memory.
const defaultFlusherIdleTTL = 5 * time.Minute

// BlockRecord pairs an assembled block with its RLS scope and session metadata for persistence.
type BlockRecord struct {
	Scope          db.Scope
	WorkspaceID    uuid.UUID
	SessionID      uuid.UUID
	IdempotencyKey string
	Block          protocol.AssembledBlock
}

// BlockPersistFunc persists a batch of assembled blocks (e.g. UPSERT into message_blocks).
type BlockPersistFunc func(ctx context.Context, records []BlockRecord) error

// FlusherConfig configures a BlockFlusher.
type FlusherConfig struct {
	Pool          *pgxpool.Pool
	FlushInterval time.Duration
	TickInterval  time.Duration
	// IdleTTL evicts messages that have not received a delta for this long after
	// flushing them. Defaults to 5 minutes.
	IdleTTL   time.Duration
	Clock     func() time.Time
	PersistFn BlockPersistFunc
	Logger    *slog.Logger
}

type blockMeta struct {
	scope          db.Scope
	workspaceID    uuid.UUID
	sessionID      uuid.UUID
	idempotencyKey string
	lastSeen       time.Time
}

// Flusher wraps protocol.BlockAssembler to provide 500ms-1s throttled UPSERT into
// message_blocks, with forced immediate flush on block completion, status transition,
// error, or graceful shutdown.
type Flusher struct {
	pool         *pgxpool.Pool
	assembler    *protocol.BlockAssembler
	tickInterval time.Duration
	idleTTL      time.Duration
	now          func() time.Time
	persistFn    BlockPersistFunc
	logger       *slog.Logger

	mu        sync.Mutex
	meta      map[protocol.BlockKey]blockMeta
	flushLock sync.Mutex

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	started  bool
}

// NewFlusher creates a Flusher configured with 500ms-1s throttling.
func NewFlusher(cfg FlusherConfig) (*Flusher, error) {
	if cfg.PersistFn == nil && cfg.Pool == nil {
		return nil, errors.New("gateway: flusher requires either Pool or PersistFn")
	}

	var opts []protocol.BlockAssemblerOption
	if cfg.FlushInterval > 0 {
		opts = append(opts, protocol.WithFlushInterval(cfg.FlushInterval))
	}
	if cfg.Clock != nil {
		opts = append(opts, protocol.WithClock(cfg.Clock))
	}

	tickInterval := cfg.TickInterval
	if tickInterval <= 0 {
		tickInterval = defaultFlusherTickInterval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	idleTTL := cfg.IdleTTL
	if idleTTL <= 0 {
		idleTTL = defaultFlusherIdleTTL
	}
	now := cfg.Clock
	if now == nil {
		now = time.Now
	}

	f := &Flusher{
		pool:         cfg.Pool,
		assembler:    protocol.NewBlockAssembler(opts...),
		tickInterval: tickInterval,
		idleTTL:      idleTTL,
		now:          now,
		logger:       logger,
		meta:         make(map[protocol.BlockKey]blockMeta),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	if cfg.PersistFn != nil {
		f.persistFn = cfg.PersistFn
	} else {
		f.persistFn = f.persistPostgres
	}
	return f, nil
}

// Assembler exposes the underlying BlockAssembler (e.g. for inspecting dirty count in tests).
func (f *Flusher) Assembler() *protocol.BlockAssembler {
	return f.assembler
}

// Push applies an incremental delta to the in-memory BlockAssembler.
// If delta.Completed is true, the block is flushed immediately to storage.
//
// A final block carries authoritative full content. Before applying it we flush
// and evict the message's accumulated state so the final text replaces rather
// than appends to the streamed text (nodes may send cumulative content), and a
// retried final delivery cannot double the persisted content.
func (f *Flusher) Push(
	ctx context.Context,
	scope db.Scope,
	workspaceID uuid.UUID,
	sessionID uuid.UUID,
	idempotencyKey string,
	delta protocol.BlockDelta,
) (protocol.AssembledBlock, error) {
	if delta.Completed {
		if _, err := f.FlushMessage(ctx, delta.MessageID); err != nil {
			return protocol.AssembledBlock{}, err
		}
		f.assembler.EvictMessage(delta.MessageID)
		f.evictMetaByMessage(delta.MessageID)
	}

	assembled, err := f.assembler.ApplyDelta(delta)
	if err != nil {
		return protocol.AssembledBlock{}, err
	}

	key := protocol.BlockKey{MessageID: delta.MessageID, SeqIndex: delta.SeqIndex}
	f.mu.Lock()
	f.meta[key] = blockMeta{
		scope:          cloneScope(scope),
		workspaceID:    workspaceID,
		sessionID:      sessionID,
		idempotencyKey: idempotencyKey,
		lastSeen:       f.now(),
	}
	f.mu.Unlock()

	if delta.Completed {
		if _, flushErr := f.FlushMessage(ctx, delta.MessageID); flushErr != nil {
			return assembled, flushErr
		}
		// A final block terminates the message: drop assembled state now so a
		// caller that never calls FlushAndEvictMessage still cannot leak memory.
		f.assembler.EvictMessage(delta.MessageID)
		f.evictMetaByMessage(delta.MessageID)
	}
	return assembled, nil
}

// FlushDirty persists blocks eligible for flush (dirty >= 500ms-1s or marked Completed).
func (f *Flusher) FlushDirty(ctx context.Context) (int, error) {
	f.flushLock.Lock()
	defer f.flushLock.Unlock()

	blocks := f.assembler.DrainDirty()
	if len(blocks) == 0 {
		return 0, nil
	}
	return f.persistAssembled(ctx, blocks, false)
}

// FlushMessage forces an immediate flush of all dirty blocks belonging to messageID,
// bypassing the throttle interval (used on status transition, error, or completion).
func (f *Flusher) FlushMessage(ctx context.Context, messageID uuid.UUID) (int, error) {
	f.flushLock.Lock()
	defer f.flushLock.Unlock()

	blocks := f.assembler.FlushMessage(messageID)
	if len(blocks) == 0 {
		return 0, nil
	}
	return f.persistAssembled(ctx, blocks, false)
}

// FlushAndEvictMessage forces an immediate flush of messageID's dirty blocks and evicts
// the message from in-memory tracking only after persistence succeeds.
func (f *Flusher) FlushAndEvictMessage(ctx context.Context, messageID uuid.UUID) (int, error) {
	f.flushLock.Lock()
	defer f.flushLock.Unlock()

	blocks := f.assembler.FlushMessage(messageID)
	var n int
	if len(blocks) > 0 {
		var err error
		n, err = f.persistAssembled(ctx, blocks, false)
		if err != nil {
			return 0, err
		}
	}
	f.assembler.EvictMessage(messageID)
	f.evictMetaByMessage(messageID)
	return n, nil
}

// FlushAndEvictSession flushes every tracked message in sessionID and evicts
// them from the assembler once persistence succeeds (session completion).
func (f *Flusher) FlushAndEvictSession(ctx context.Context, sessionID uuid.UUID) (int, error) {
	f.mu.Lock()
	seen := make(map[uuid.UUID]struct{})
	var msgIDs []uuid.UUID
	for key, m := range f.meta {
		if m.sessionID != sessionID {
			continue
		}
		if _, ok := seen[key.MessageID]; !ok {
			seen[key.MessageID] = struct{}{}
			msgIDs = append(msgIDs, key.MessageID)
		}
	}
	f.mu.Unlock()

	total := 0
	for _, mid := range msgIDs {
		n, err := f.FlushAndEvictMessage(ctx, mid)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// evictIdle flushes and evicts messages that have not received a delta within
// idleTTL. It is called from the background loop so abandoned streams (node
// crash, hard disconnect) cannot pin memory forever.
func (f *Flusher) evictIdle(ctx context.Context, now time.Time) (int, error) {
	f.mu.Lock()
	seen := make(map[uuid.UUID]struct{})
	var idle []uuid.UUID
	for key, m := range f.meta {
		if m.lastSeen.IsZero() || now.Sub(m.lastSeen) < f.idleTTL {
			continue
		}
		if _, ok := seen[key.MessageID]; ok {
			continue
		}
		seen[key.MessageID] = struct{}{}
		idle = append(idle, key.MessageID)
	}
	f.mu.Unlock()

	total := 0
	for _, mid := range idle {
		n, err := f.FlushAndEvictMessage(ctx, mid)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// FlushSession forces an immediate flush of every dirty block belonging to sessionID
// (used on session terminal transitions or errors).
func (f *Flusher) FlushSession(ctx context.Context, sessionID uuid.UUID) (int, error) {
	f.mu.Lock()
	seen := make(map[uuid.UUID]struct{})
	var msgIDs []uuid.UUID
	for key, m := range f.meta {
		if m.sessionID == sessionID {
			if _, ok := seen[key.MessageID]; !ok {
				seen[key.MessageID] = struct{}{}
				msgIDs = append(msgIDs, key.MessageID)
			}
		}
	}
	f.mu.Unlock()

	total := 0
	for _, mid := range msgIDs {
		n, err := f.FlushMessage(ctx, mid)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// FlushAll forces an immediate flush of all dirty blocks across all messages (used on shutdown).
func (f *Flusher) FlushAll(ctx context.Context) (int, error) {
	f.flushLock.Lock()
	defer f.flushLock.Unlock()

	blocks := f.assembler.FlushAll()
	if len(blocks) == 0 {
		return 0, nil
	}
	return f.persistAssembled(ctx, blocks, false)
}

// Start runs the background periodic throttle flush loop until ctx is cancelled or Stop is called.
func (f *Flusher) Start(ctx context.Context) {
	f.mu.Lock()
	f.started = true
	f.mu.Unlock()

	defer close(f.doneCh)
	ticker := time.NewTicker(f.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-f.stopCh:
			return
		case <-ticker.C:
			if _, err := f.FlushDirty(ctx); err != nil && ctx.Err() == nil {
				f.logger.WarnContext(ctx, "gateway flusher periodic flush failed", slog.Any("error", err))
			}
			if _, err := f.evictIdle(ctx, f.now()); err != nil && ctx.Err() == nil {
				f.logger.WarnContext(ctx, "gateway flusher idle eviction failed", slog.Any("error", err))
			}
		}
	}
}

// Shutdown stops the background ticker loop and flushes all remaining dirty blocks to PostgreSQL.
func (f *Flusher) Shutdown(ctx context.Context) error {
	f.stopOnce.Do(func() {
		close(f.stopCh)
	})
	f.mu.Lock()
	wasStarted := f.started
	f.mu.Unlock()
	if wasStarted {
		select {
		case <-f.doneCh:
		case <-ctx.Done():
			// Still attempt forced flush with non-cancelled context or ctx.
		}
	}
	_, err := f.FlushAll(ctx)
	return err
}

func (f *Flusher) persistAssembled(ctx context.Context, blocks []protocol.AssembledBlock, evictMeta bool) (int, error) {
	records := make([]BlockRecord, 0, len(blocks))
	f.mu.Lock()
	for _, b := range blocks {
		key := protocol.BlockKey{MessageID: b.MessageID, SeqIndex: b.SeqIndex}
		m := f.meta[key]
		records = append(records, BlockRecord{
			Scope:          cloneScope(m.scope),
			WorkspaceID:    m.workspaceID,
			SessionID:      m.sessionID,
			IdempotencyKey: m.idempotencyKey,
			Block:          b,
		})
		if evictMeta {
			delete(f.meta, key)
		}
	}
	f.mu.Unlock()

	if err := f.persistFn(ctx, records); err != nil {
		// Re-queue failed blocks back into assembler so data is not lost on transient error.
		for _, rec := range records {
			_, _ = f.assembler.ApplyDelta(protocol.BlockDelta{
				MessageID:    rec.Block.MessageID,
				SeqIndex:     rec.Block.SeqIndex,
				BlockType:    rec.Block.BlockType,
				ToolID:       rec.Block.ToolID,
				ToolCallID:   rec.Block.ToolCallID,
				AttachmentID: rec.Block.AttachmentID,
				Completed:    rec.Block.Completed,
			})
		}
		return 0, err
	}
	return len(records), nil
}

func (f *Flusher) evictMetaByMessage(messageID uuid.UUID) {
	f.mu.Lock()
	for key := range f.meta {
		if key.MessageID == messageID {
			delete(f.meta, key)
		}
	}
	f.mu.Unlock()
}

type scopeBatchKey struct {
	userID      string
	deviceID    string
	workspaceID string
}

func (f *Flusher) persistPostgres(ctx context.Context, records []BlockRecord) error {
	if len(records) == 0 {
		return nil
	}

	batches := make(map[scopeBatchKey][]BlockRecord)
	order := make([]scopeBatchKey, 0, 4)
	for _, rec := range records {
		k := scopeBatchKey{
			userID:      uuidPtrStr(rec.Scope.UserID),
			deviceID:    uuidPtrStr(rec.Scope.DeviceID),
			workspaceID: uuidPtrStr(rec.Scope.WorkspaceID),
		}
		if _, exists := batches[k]; !exists {
			order = append(order, k)
		}
		batches[k] = append(batches[k], rec)
	}

	for _, k := range order {
		recs := batches[k]
		scope := recs[0].Scope
		if err := db.WithScopeTx(ctx, f.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
			for _, rec := range recs {
				if err := upsertMessageBlockTx(ctx, tx, rec); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("gateway flusher persist blocks: %w", err)
		}
	}
	return nil
}

func upsertMessageBlockTx(ctx context.Context, tx pgx.Tx, rec BlockRecord) error {
	redactedContent, _ := protocol.RedactText(rec.Block.Content)
	payloadBytes := rec.Block.Payload
	if len(payloadBytes) == 0 || !json.Valid(payloadBytes) {
		payloadBytes = []byte("{}")
	}
	redactedPayload, _ := protocol.RedactJSON(payloadBytes)

	var toolCallID *string
	if rec.Block.ToolCallID != "" {
		tc := rec.Block.ToolCallID
		toolCallID = &tc
	}
	var idemKey *string
	if rec.IdempotencyKey != "" {
		k := perBlockIdempotencyKey(rec.IdempotencyKey, rec.Block.MessageID, rec.Block.SeqIndex)
		idemKey = &k
	}

	const q = `
		INSERT INTO message_blocks (
			message_id, session_id, workspace_id, seq_index, block_type,
			content, payload, tool_id, tool_call_id, attachment_id, idempotency_key
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7::jsonb, $8, $9, $10, $11
		)
		ON CONFLICT (message_id, seq_index) DO UPDATE
		SET content       = CASE WHEN $12 THEN EXCLUDED.content ELSE message_blocks.content END,
		    payload       = CASE WHEN $12 THEN EXCLUDED.payload ELSE message_blocks.payload END,
		    tool_id       = COALESCE(EXCLUDED.tool_id, message_blocks.tool_id),
		    tool_call_id  = COALESCE(EXCLUDED.tool_call_id, message_blocks.tool_call_id),
		    attachment_id = COALESCE(EXCLUDED.attachment_id, message_blocks.attachment_id)`

	_, err := tx.Exec(
		ctx,
		q,
		rec.Block.MessageID,
		rec.SessionID,
		rec.WorkspaceID,
		rec.Block.SeqIndex,
		string(rec.Block.BlockType),
		redactedContent,
		redactedPayload,
		rec.Block.ToolID,
		toolCallID,
		rec.Block.AttachmentID,
		idemKey,
		rec.Block.Completed,
	)
	return err
}

func perBlockIdempotencyKey(batchKey string, messageID uuid.UUID, seqIndex int32) string {
	raw := fmt.Sprintf("%s#%s:%d", batchKey, messageID.String(), seqIndex)
	if len(raw) <= 160 {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "blk_" + hex.EncodeToString(sum[:])
}

func cloneScope(s db.Scope) db.Scope {
	var out db.Scope
	if s.UserID != nil {
		u := *s.UserID
		out.UserID = &u
	}
	if s.DeviceID != nil {
		d := *s.DeviceID
		out.DeviceID = &d
	}
	if s.WorkspaceID != nil {
		w := *s.WorkspaceID
		out.WorkspaceID = &w
	}
	return out
}

func uuidPtrStr(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}
