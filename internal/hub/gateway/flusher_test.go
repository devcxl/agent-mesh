package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type recordingPersist struct {
	mu      sync.Mutex
	batches [][]BlockRecord
	err     error
	calls   int
	ch      chan struct{}
}

func (p *recordingPersist) persist(_ context.Context, records []BlockRecord) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.batches = append(p.batches, append([]BlockRecord(nil), records...))
	if p.ch != nil {
		select {
		case p.ch <- struct{}{}:
		default:
		}
	}
	return p.err
}

func (p *recordingPersist) snapshot() (int, [][]BlockRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, append([][]BlockRecord(nil), p.batches...)
}

func (p *recordingPersist) setErr(err error) {
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
}

func newTestFlusher(t *testing.T, p *recordingPersist, now *time.Time) *Flusher {
	t.Helper()
	f, err := NewFlusher(FlusherConfig{
		PersistFn:     p.persist,
		TickInterval:  time.Hour,
		FlushInterval: 500 * time.Millisecond,
		Clock:         func() time.Time { return *now },
	})
	if err != nil {
		t.Fatalf("new flusher: %v", err)
	}
	return f
}

func deltaFor(messageID uuid.UUID, seq int32, completed bool) protocol.BlockDelta {
	return protocol.BlockDelta{
		MessageID: messageID,
		SeqIndex:  seq,
		BlockType: protocol.BlockTypeText,
		TextDelta: "chunk",
		Completed: completed,
	}
}

func TestFlusherThrottledDirtyAggregation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	msgID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(msgID, 0, false)); err != nil {
		t.Fatalf("push 0: %v", err)
	}
	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(msgID, 1, false)); err != nil {
		t.Fatalf("push 1: %v", err)
	}
	if got := f.Assembler().DirtyCount(); got != 2 {
		t.Fatalf("dirty count = %d, want 2", got)
	}

	// Before the throttle interval nothing is persisted.
	if n, err := f.FlushDirty(ctx); err != nil || n != 0 {
		t.Fatalf("early flush = %d, %v; want 0, nil", n, err)
	}
	if calls, _ := p.snapshot(); calls != 0 {
		t.Fatalf("persist calls = %d, want 0", calls)
	}

	now = now.Add(600 * time.Millisecond)
	if n, err := f.FlushDirty(ctx); err != nil || n != 2 {
		t.Fatalf("throttled flush = %d, %v; want 2, nil", n, err)
	}
	if got := f.Assembler().DirtyCount(); got != 0 {
		t.Fatalf("dirty count after flush = %d, want 0", got)
	}

	calls, batches := p.snapshot()
	if calls != 1 || len(batches) != 1 || len(batches[0]) != 2 {
		t.Fatalf("unexpected persist batches: calls=%d batches=%v", calls, batches)
	}
	first := batches[0][0]
	if first.Scope.UserID == nil || *first.Scope.UserID != userID {
		t.Fatalf("scope leaked: %+v", first.Scope)
	}
	if first.WorkspaceID != wsID || first.SessionID != sessionID {
		t.Fatalf("metadata mismatch: %+v", first)
	}
	if first.Block.Content != "chunk" {
		t.Fatalf("block content = %q", first.Block.Content)
	}
}

func TestFlusherCompletedBlockFlushesImmediately(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	msgID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	if _, err := f.Push(ctx, scope, wsID, sessionID, "idem-1", deltaFor(msgID, 0, true)); err != nil {
		t.Fatalf("push completed: %v", err)
	}
	calls, batches := p.snapshot()
	if calls != 1 || len(batches) != 1 || len(batches[0]) != 1 {
		t.Fatalf("unexpected immediate flush: calls=%d batches=%v", calls, batches)
	}
	if batches[0][0].IdempotencyKey != "idem-1" {
		t.Fatalf("idempotency key = %q", batches[0][0].IdempotencyKey)
	}
	if got := f.Assembler().DirtyCount(); got != 0 {
		t.Fatalf("dirty count = %d, want 0", got)
	}
}

func TestFlusherForcedFlushScopes(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID := uuid.New(), uuid.New()
	sessionA, sessionB := uuid.New(), uuid.New()
	msgA1, msgA2, msgB := uuid.New(), uuid.New(), uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	for _, item := range []struct {
		session uuid.UUID
		msg     uuid.UUID
	}{
		{sessionA, msgA1},
		{sessionA, msgA2},
		{sessionB, msgB},
	} {
		if _, err := f.Push(ctx, scope, wsID, item.session, "", deltaFor(item.msg, 0, false)); err != nil {
			t.Fatalf("push: %v", err)
		}
	}

	// FlushMessage bypasses the throttle for exactly one message.
	if n, err := f.FlushMessage(ctx, msgA1); err != nil || n != 1 {
		t.Fatalf("flush message = %d, %v; want 1, nil", n, err)
	}
	if got := f.Assembler().DirtyCount(); got != 2 {
		t.Fatalf("dirty after message flush = %d, want 2", got)
	}

	// FlushSession flushes every message in the session, leaving the other session dirty.
	if n, err := f.FlushSession(ctx, sessionA); err != nil || n != 1 {
		t.Fatalf("flush session = %d, %v; want 1, nil", n, err)
	}
	if got := f.Assembler().DirtyCount(); got != 1 {
		t.Fatalf("dirty after session flush = %d, want 1", got)
	}

	// FlushAll drains everything.
	if n, err := f.FlushAll(ctx); err != nil || n != 1 {
		t.Fatalf("flush all = %d, %v; want 1, nil", n, err)
	}
	if got := f.Assembler().DirtyCount(); got != 0 {
		t.Fatalf("dirty after flush all = %d, want 0", got)
	}
}

func TestFlusherPersistFailureRequeuesBlocks(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{err: errors.New("transient db failure")}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	msgID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(msgID, 0, true)); err == nil {
		t.Fatal("expected completed push to surface persist error")
	}
	if got := f.Assembler().DirtyCount(); got != 1 {
		t.Fatalf("dirty count after failure = %d, want 1", got)
	}

	p.setErr(nil)
	if n, err := f.FlushAll(ctx); err != nil || n != 1 {
		t.Fatalf("retry flush = %d, %v; want 1, nil", n, err)
	}
	if got := f.Assembler().DirtyCount(); got != 0 {
		t.Fatalf("dirty after retry = %d, want 0", got)
	}
}

func TestFlusherFlushAndEvictMessage(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	msgID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(msgID, 0, false)); err != nil {
		t.Fatalf("push: %v", err)
	}
	if n, err := f.FlushAndEvictMessage(ctx, msgID); err != nil || n != 1 {
		t.Fatalf("flush and evict = %d, %v; want 1, nil", n, err)
	}
	if _, ok := f.Assembler().GetBlock(msgID, 0); ok {
		t.Fatal("block still tracked after eviction")
	}
	f.mu.Lock()
	metaCount := len(f.meta)
	f.mu.Unlock()
	if metaCount != 0 {
		t.Fatalf("meta entries = %d, want 0", metaCount)
	}
}

func TestFlusherFlushAndEvictSession(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID := uuid.New(), uuid.New()
	sessionA, sessionB := uuid.New(), uuid.New()
	msgA, msgB := uuid.New(), uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	if _, err := f.Push(ctx, scope, wsID, sessionA, "", deltaFor(msgA, 0, false)); err != nil {
		t.Fatalf("push A: %v", err)
	}
	if _, err := f.Push(ctx, scope, wsID, sessionB, "", deltaFor(msgB, 0, false)); err != nil {
		t.Fatalf("push B: %v", err)
	}
	if n, err := f.FlushAndEvictSession(ctx, sessionA); err != nil || n != 1 {
		t.Fatalf("flush and evict session = %d, %v; want 1, nil", n, err)
	}
	if _, ok := f.Assembler().GetBlock(msgA, 0); ok {
		t.Fatal("session A block still tracked after eviction")
	}
	if _, ok := f.Assembler().GetBlock(msgB, 0); !ok {
		t.Fatal("session B block must remain tracked")
	}
}

func TestFlusherEvictsIdleMessages(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f, err := NewFlusher(FlusherConfig{
		PersistFn:     p.persist,
		TickInterval:  time.Hour,
		FlushInterval: 500 * time.Millisecond,
		IdleTTL:       time.Minute,
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new flusher: %v", err)
	}
	ctx := context.Background()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	msgID := uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(msgID, 0, false)); err != nil {
		t.Fatalf("push: %v", err)
	}

	// Not idle yet.
	if n, err := f.evictIdle(ctx, now.Add(30*time.Second)); err != nil || n != 0 {
		t.Fatalf("early evict = %d, %v; want 0, nil", n, err)
	}
	if _, ok := f.Assembler().GetBlock(msgID, 0); !ok {
		t.Fatal("block evicted before idle TTL")
	}

	if n, err := f.evictIdle(ctx, now.Add(2*time.Minute)); err != nil || n != 1 {
		t.Fatalf("idle evict = %d, %v; want 1, nil", n, err)
	}
	if _, ok := f.Assembler().GetBlock(msgID, 0); ok {
		t.Fatal("idle block still tracked after eviction")
	}
}

func TestFlusherStartPeriodicFlushAndShutdown(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{ch: make(chan struct{}, 1)}
	f, err := NewFlusher(FlusherConfig{
		PersistFn:     p.persist,
		TickInterval:  time.Millisecond,
		FlushInterval: 500 * time.Millisecond,
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new flusher: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(uuid.New(), 0, false)); err != nil {
		t.Fatalf("push: %v", err)
	}

	// Advance past the throttle window so the first tick drains the block.
	now = now.Add(time.Second)
	go f.Start(ctx)

	select {
	case <-p.ch:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("periodic flusher did not persist within timeout")
	}
	cancel()
	if err := f.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	// Shutdown is idempotent.
	if err := f.Shutdown(ctx); err != nil {
		t.Fatalf("second shutdown: %v", err)
	}
}

func TestFlusherShutdownFlushesRemainingDirty(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID, sessionID := uuid.New(), uuid.New(), uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	if _, err := f.Push(ctx, scope, wsID, sessionID, "", deltaFor(uuid.New(), 0, false)); err != nil {
		t.Fatalf("push: %v", err)
	}
	if err := f.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	calls, batches := p.snapshot()
	if calls != 1 || len(batches[0]) != 1 {
		t.Fatalf("shutdown flush calls=%d batches=%v", calls, batches)
	}
}

func TestFlusherRequiresPersistBackend(t *testing.T) {
	if _, err := NewFlusher(FlusherConfig{}); err == nil {
		t.Fatal("expected error when neither Pool nor PersistFn is provided")
	}
}

// TestFlusherFinalBlockIsAuthoritative pins P1-5: a final block may carry the
// cumulative text that was already streamed as deltas, so it must replace the
// assembled content instead of being appended to it. Re-delivering the same
// final block (idempotent retry) must also remain stable.
func TestFlusherFinalBlockIsAuthoritative(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &recordingPersist{}
	f := newTestFlusher(t, p, &now)
	ctx := context.Background()
	userID, wsID, sessionID, msgID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}

	push := func(text string, completed bool) {
		t.Helper()
		delta := deltaFor(msgID, 0, completed)
		delta.TextDelta = text
		if _, err := f.Push(ctx, scope, wsID, sessionID, "idem-final", delta); err != nil {
			t.Fatalf("push %q: %v", text, err)
		}
	}

	push("Hel", false)
	push("lo wor", false)
	push("ld", false)
	push("Hello world", true)

	if got := lastPersistedContent(t, p, msgID, 0); got != "Hello world" {
		t.Fatalf("final block persisted content = %q, want %q (no streamed prefix duplication)", got, "Hello world")
	}

	// A retried final delivery must not double the text either.
	push("Hello world", true)
	if got := lastPersistedContent(t, p, msgID, 0); got != "Hello world" {
		t.Fatalf("retried final block persisted content = %q, want %q", got, "Hello world")
	}

	// The final flush evicts in-memory state for the message.
	if _, ok := f.Assembler().GetBlock(msgID, 0); ok {
		t.Fatal("expected final block to be evicted from the assembler")
	}
}

func lastPersistedContent(t *testing.T, p *recordingPersist, messageID uuid.UUID, seq int32) string {
	t.Helper()
	_, batches := p.snapshot()
	content := ""
	for _, batch := range batches {
		for _, rec := range batch {
			if rec.Block.MessageID == messageID && rec.Block.SeqIndex == seq {
				content = rec.Block.Content
			}
		}
	}
	return content
}
