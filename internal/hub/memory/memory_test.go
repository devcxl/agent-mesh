package memory

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/devcxl/agent-mesh/internal/db"
)

// --- fake WorkerStore -------------------------------------------------------

type fakeRun struct {
	id        uuid.UUID
	workspace uuid.UUID
	session   uuid.UUID
	upTo      *uuid.UUID
	hash      string
	status    string
	token     uuid.UUID
	attempt   int32
	max       int16
	nextRetry time.Time
	expires   time.Time
	finished  *time.Time
	extracted []uuid.UUID
	errorCode string
}

type fakeStore struct {
	mu         sync.Mutex
	runs       map[uuid.UUID]*fakeRun
	order      []uuid.UUID
	sessions   map[uuid.UUID]SessionSnapshot
	latest     map[uuid.UUID]*MessageRef
	counts     map[uuid.UUID]int64
	input      ExtractionInput
	inputErr   error
	persisted  []PersistParams
	persistErr error
	now        func() time.Time

	missingSessions []uuid.UUID
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		runs:     make(map[uuid.UUID]*fakeRun),
		sessions: make(map[uuid.UUID]SessionSnapshot),
		latest:   make(map[uuid.UUID]*MessageRef),
		counts:   make(map[uuid.UUID]int64),
		now:      time.Now,
	}
}

func (f *fakeStore) addRun(sessionID, workspaceID uuid.UUID, hash string, maxAttempts int16) *fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := &fakeRun{
		id:        uuid.New(),
		workspace: workspaceID,
		session:   sessionID,
		hash:      hash,
		status:    "queued",
		max:       maxAttempts,
		nextRetry: f.now().Add(-time.Second),
	}
	f.runs[run.id] = run
	f.order = append(f.order, run.id)
	return run
}

func (f *fakeStore) snapshot(run *fakeRun) db.MemoryExtractionRun {
	out := db.MemoryExtractionRun{
		ID:                 uuidToPG(run.id),
		WorkspaceID:        uuidToPG(run.workspace),
		SessionID:          uuidToPG(run.session),
		Status:             run.status,
		InputHash:          run.hash,
		AttemptCount:       run.attempt,
		MaxAttempts:        run.max,
		TokenUsage:         []byte("{}"),
		ExtractedMemoryIds: make([]pgtype.UUID, 0, len(run.extracted)),
	}
	if run.upTo != nil {
		out.UpToMessageID = uuidToPG(*run.upTo)
	}
	if run.token != uuid.Nil {
		out.ClaimToken = uuidToPG(run.token)
		out.ClaimExpiresAt = pgtype.Timestamptz{Time: run.expires, Valid: true}
	}
	if run.finished != nil {
		out.FinishedAt = pgtype.Timestamptz{Time: *run.finished, Valid: true}
	}
	if run.errorCode != "" {
		code := run.errorCode
		out.ErrorCode = &code
	}
	for _, id := range run.extracted {
		out.ExtractedMemoryIds = append(out.ExtractedMemoryIds, uuidToPG(id))
	}
	return out
}

func (f *fakeStore) SessionSnapshot(_ context.Context, sessionID uuid.UUID) (SessionSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snapshot, ok := f.sessions[sessionID]
	if !ok {
		return SessionSnapshot{}, pgx.ErrNoRows
	}
	return snapshot, nil
}

func (f *fakeStore) LatestSessionMessage(_ context.Context, sessionID uuid.UUID) (*MessageRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref, ok := f.latest[sessionID]
	if !ok || ref == nil {
		return nil, pgx.ErrNoRows
	}
	copied := *ref
	return &copied, nil
}

func (f *fakeStore) CountSessionMessages(_ context.Context, sessionID uuid.UUID) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[sessionID], nil
}

func (f *fakeStore) TerminalSessionsMissingExtraction(_ context.Context, _ time.Time, _ int) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uuid.UUID(nil), f.missingSessions...), nil
}

func (f *fakeStore) EnqueueExtractionRun(_ context.Context, params EnqueueParams) (*db.MemoryExtractionRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.order {
		run := f.runs[id]
		if run.session == params.SessionID && run.hash == params.InputHash &&
			(run.status == "queued" || run.status == "running") {
			return nil, nil
		}
	}
	run := &fakeRun{
		id:        uuid.New(),
		workspace: params.WorkspaceID,
		session:   params.SessionID,
		upTo:      params.UpToMessageID,
		hash:      params.InputHash,
		status:    "queued",
		max:       params.MaxAttempts,
		nextRetry: f.now().Add(-time.Second),
	}
	f.runs[run.id] = run
	f.order = append(f.order, run.id)
	out := f.snapshot(run)
	return &out, nil
}

func (f *fakeStore) ClaimExtractionRuns(_ context.Context, params ClaimParams) ([]db.MemoryExtractionRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reapLocked()
	lease := time.Duration(params.LeaseSeconds) * time.Second
	var out []db.MemoryExtractionRun
	for _, id := range f.order {
		if len(out) >= params.BatchSize {
			break
		}
		run := f.runs[id]
		if run.status != "queued" || run.attempt >= int32(run.max) || run.nextRetry.After(f.now()) {
			continue
		}
		run.attempt++
		run.status = "running"
		run.token = uuid.New()
		run.expires = f.now().Add(lease)
		out = append(out, f.snapshot(run))
	}
	return out, nil
}

func (f *fakeStore) HeartbeatExtractionRun(_ context.Context, params HeartbeatParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.runs[params.RunID]
	if !ok || run.status != "running" || run.token != params.ClaimToken {
		return false, nil
	}
	run.expires = f.now().Add(time.Duration(params.LeaseSeconds) * time.Second)
	return true, nil
}

func (f *fakeStore) FailExtractionRun(_ context.Context, params FailParams) (*db.MemoryExtractionRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.runs[params.RunID]
	if !ok || run.status != "running" || run.token != params.ClaimToken {
		return nil, pgx.ErrNoRows
	}
	run.token = uuid.Nil
	run.errorCode = params.ErrorCode
	if run.attempt >= int32(run.max) {
		now := f.now()
		run.status = "dead_letter"
		run.finished = &now
	} else {
		run.status = "queued"
		run.nextRetry = f.now().Add(-time.Second)
	}
	out := f.snapshot(run)
	return &out, nil
}

func (f *fakeStore) ReapExtractionClaims(context.Context, int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reapLocked(), nil
}

func (f *fakeStore) reapLocked() int {
	count := 0
	now := f.now()
	for _, id := range f.order {
		run := f.runs[id]
		if run.status != "running" || run.expires.After(now) {
			continue
		}
		count++
		run.token = uuid.Nil
		if run.attempt >= int32(run.max) {
			run.status = "dead_letter"
			run.finished = &now
			run.errorCode = "max_attempts_exhausted"
		} else {
			run.status = "queued"
			run.nextRetry = now.Add(-time.Second)
			run.errorCode = "claim_expired_requeued"
		}
	}
	return count
}

func (f *fakeStore) LoadExtractionInput(_ context.Context, run db.MemoryExtractionRun, _ int) (ExtractionInput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inputErr != nil {
		return ExtractionInput{}, f.inputErr
	}
	out := f.input
	out.RunID = pgToUUID(run.ID)
	out.WorkspaceID = pgToUUID(run.WorkspaceID)
	out.SessionID = pgToUUID(run.SessionID)
	out.UpToMessageID = pgToUUIDPtr(run.UpToMessageID)
	out.Blocks = append([]MessageBlock(nil), f.input.Blocks...)
	return out, nil
}

func (f *fakeStore) PersistExtraction(_ context.Context, params PersistParams) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.runs[pgToUUID(params.Run.ID)]
	if !ok || run.status != "running" || run.token != pgToUUID(params.Run.ClaimToken) {
		return nil, pgx.ErrNoRows
	}
	if f.persistErr != nil {
		return nil, f.persistErr
	}
	f.persisted = append(f.persisted, params)
	ids := make([]uuid.UUID, 0, len(params.Candidates))
	for range params.Candidates {
		ids = append(ids, uuid.New())
	}
	now := f.now()
	run.status = "succeeded"
	run.finished = &now
	run.extracted = append(run.extracted, ids...)
	return ids, nil
}

func (f *fakeStore) revoke(runID uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if run, ok := f.runs[runID]; ok {
		run.token = uuid.Nil
	}
}

func (f *fakeStore) expire(runID uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if run, ok := f.runs[runID]; ok {
		run.expires = f.now().Add(-time.Second)
	}
}

func (f *fakeStore) runStatus(runID uuid.UUID) (string, int32, uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := f.runs[runID]
	if run == nil {
		return "", 0, uuid.Nil
	}
	return run.status, run.attempt, run.token
}

// --- worker tests -----------------------------------------------------------

func TestWorkerDeadLetterAfterMaxAttempts(t *testing.T) {
	store := newFakeStore()
	wsID, sessionID := uuid.New(), uuid.New()
	run := store.addRun(sessionID, wsID, "hash-dead", 2)

	worker, err := NewWorker(WorkerConfig{
		Store: store,
		Extractor: ExtractorFunc(func(context.Context, ExtractionInput) (ExtractionResult, error) {
			return ExtractionResult{}, errors.New("boom")
		}),
		Lease:    time.Minute,
		WorkerID: "test-worker",
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	ctx := context.Background()

	stats, err := worker.ProcessOnce(ctx)
	if err != nil {
		t.Fatalf("ProcessOnce #1: %v", err)
	}
	if stats.Claimed != 1 || stats.Failed != 1 || stats.DeadLettered != 0 {
		t.Fatalf("unexpected stats #1: %+v", stats)
	}
	if status, attempt, _ := store.runStatus(run.id); status != "queued" || attempt != 1 {
		t.Fatalf("expected queued attempt=1, got status=%s attempt=%d", status, attempt)
	}

	stats, err = worker.ProcessOnce(ctx)
	if err != nil {
		t.Fatalf("ProcessOnce #2: %v", err)
	}
	if stats.Claimed != 1 || stats.DeadLettered != 1 {
		t.Fatalf("unexpected stats #2: %+v", stats)
	}
	if status, attempt, _ := store.runStatus(run.id); status != "dead_letter" || attempt != 2 {
		t.Fatalf("expected dead_letter attempt=2, got status=%s attempt=%d", status, attempt)
	}

	stats, err = worker.ProcessOnce(ctx)
	if err != nil {
		t.Fatalf("ProcessOnce #3: %v", err)
	}
	if stats.Claimed != 0 {
		t.Fatalf("dead-lettered run reclaimed: %+v", stats)
	}
}

func TestWorkerLeaseRequeueAndClaimTokenGuard(t *testing.T) {
	store := newFakeStore()
	wsID, sessionID := uuid.New(), uuid.New()
	run := store.addRun(sessionID, wsID, "hash-lease", 3)

	worker, err := NewWorker(WorkerConfig{Store: store, WorkerID: "lease-worker", Lease: time.Minute})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	ctx := context.Background()

	claimed, err := store.ClaimExtractionRuns(ctx, ClaimParams{WorkerID: "lease-worker", BatchSize: 1, LeaseSeconds: 60})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v len=%d", err, len(claimed))
	}
	token := pgToUUID(claimed[0].ClaimToken)
	before := claimed[0].ClaimExpiresAt.Time

	ok, err := store.HeartbeatExtractionRun(ctx, HeartbeatParams{RunID: run.id, ClaimToken: token, LeaseSeconds: 120})
	if err != nil || !ok {
		t.Fatalf("heartbeat: ok=%v err=%v", ok, err)
	}
	store.mu.Lock()
	after := store.runs[run.id].expires
	store.mu.Unlock()
	if !after.After(before) {
		t.Fatalf("heartbeat did not extend lease: before=%v after=%v", before, after)
	}

	store.expire(run.id)
	reaped, err := worker.Reap(ctx)
	if err != nil || reaped != 1 {
		t.Fatalf("reap: n=%d err=%v", reaped, err)
	}
	if status, attempt, claimToken := store.runStatus(run.id); status != "queued" || attempt != 1 || claimToken != uuid.Nil {
		t.Fatalf("expected requeued claim-cleared run, got status=%s attempt=%d token=%s", status, attempt, claimToken)
	}

	reclaimed, err := store.ClaimExtractionRuns(ctx, ClaimParams{WorkerID: "lease-worker", BatchSize: 1, LeaseSeconds: 60})
	if err != nil || len(reclaimed) != 1 {
		t.Fatalf("reclaim: %v len=%d", err, len(reclaimed))
	}
	if _, err := store.FailExtractionRun(ctx, FailParams{RunID: run.id, ClaimToken: token, ErrorCode: "stale", Error: "stale"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale claim token must be rejected, got %v", err)
	}
}

func TestWorkerLeaseLostSkipsPersistence(t *testing.T) {
	store := newFakeStore()
	wsID, sessionID := uuid.New(), uuid.New()
	run := store.addRun(sessionID, wsID, "hash-lost", 3)
	store.sessions[sessionID] = SessionSnapshot{ID: sessionID, WorkspaceID: wsID, AgentID: uuid.New(), Status: "completed"}
	store.input = ExtractionInput{
		WorkspaceID: wsID,
		SessionID:   sessionID,
		Blocks:      []MessageBlock{{MessageID: uuid.New(), Role: "user", BlockType: "text", Content: "remember: a fact"}},
	}

	extractor := ExtractorFunc(func(_ context.Context, _ ExtractionInput) (ExtractionResult, error) {
		store.revoke(run.id)
		return ExtractionResult{Candidates: []Candidate{{
			MemoryType: MemoryTypeFact,
			Content:    "a fact",
			Importance: 5,
			Confidence: 1,
			TrustLevel: TrustVerified,
		}}}, nil
	})
	worker, err := NewWorker(WorkerConfig{Store: store, Extractor: extractor, WorkerID: "lost-worker", Lease: time.Minute})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	stats, err := worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.LeaseLost != 1 || stats.Succeeded != 0 {
		t.Fatalf("expected lease-lost outcome, got %+v", stats)
	}
	if len(store.persisted) != 0 {
		t.Fatalf("lease-lost run must not persist, got %d", len(store.persisted))
	}
}

func TestWorkerRedactsBeforeExtractionAndPersistence(t *testing.T) {
	store := newFakeStore()
	wsID, sessionID := uuid.New(), uuid.New()
	userMessage, assistantMessage := uuid.New(), uuid.New()
	store.sessions[sessionID] = SessionSnapshot{ID: sessionID, WorkspaceID: wsID, AgentID: uuid.New(), Status: "completed"}
	store.input = ExtractionInput{
		WorkspaceID: wsID,
		SessionID:   sessionID,
		Blocks: []MessageBlock{
			{MessageID: userMessage, Role: "user", BlockType: "text", Content: "remember: creds AKIAIOSFODNN7EXAMPLE"},
			{MessageID: assistantMessage, Role: "assistant", BlockType: "text", Content: "token ghp_abcdefghijklmnopqrst"},
		},
	}
	run := store.addRun(sessionID, wsID, "hash-redact", 3)

	var observed ExtractionInput
	extractor := ExtractorFunc(func(_ context.Context, input ExtractionInput) (ExtractionResult, error) {
		observed = input
		return ExtractionResult{Candidates: []Candidate{{
			MemoryType:      MemoryTypeFact,
			Content:         "key ghp_abcdefghijklmnopqrst",
			Importance:      6,
			Confidence:      1,
			TrustLevel:      TrustVerified,
			SourceMessageID: &assistantMessage,
		}}}, nil
	})
	worker, err := NewWorker(WorkerConfig{Store: store, Extractor: extractor, WorkerID: "redact-worker", Lease: time.Minute})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	stats, err := worker.ProcessOnce(context.Background())
	if err != nil || stats.Succeeded != 1 {
		t.Fatalf("ProcessOnce: stats=%+v err=%v", stats, err)
	}
	for _, block := range observed.Blocks {
		if strings.Contains(block.Content, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(block.Content, "ghp_abcdefghijklmnopqrst") {
			t.Fatalf("extractor observed unredacted secret: %q", block.Content)
		}
	}
	if len(store.persisted) != 1 || len(store.persisted[0].Candidates) != 1 {
		t.Fatalf("expected one persisted candidate, got %+v", store.persisted)
	}
	persisted := store.persisted[0].Candidates[0]
	if strings.Contains(persisted.Content, "ghp_") {
		t.Fatalf("candidate content persisted with secret: %q", persisted.Content)
	}
	// assistant-sourced "verified" claims must be downgraded.
	if persisted.TrustLevel != TrustAgentInferred {
		t.Fatalf("expected agent_inferred trust, got %s", persisted.TrustLevel)
	}
	_ = run
}

// TestWorkerReconcileBackfillsMissingSessions covers the startup backfill for
// the post-session enqueue loss window: terminal sessions reported missing get
// a run, and a second reconcile does not duplicate an already-queued run.
func TestWorkerReconcileBackfillsMissingSessions(t *testing.T) {
	store := newFakeStore()
	s1, s2 := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{s1, s2} {
		ws := uuid.New()
		store.sessions[id] = SessionSnapshot{ID: id, WorkspaceID: ws, AgentID: uuid.New(), Status: "completed"}
		latest := uuid.New()
		store.latest[id] = &MessageRef{ID: latest}
		store.counts[id] = 2
	}
	store.missingSessions = []uuid.UUID{s1, s2}

	worker, err := NewWorker(WorkerConfig{Store: store, WorkerID: "reconcile-worker", Lease: time.Minute})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	n, err := worker.Reconcile(context.Background(), time.Now().Add(-time.Hour), 10)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if n != 2 {
		t.Fatalf("Reconcile enqueued %d, want 2", n)
	}
	store.mu.Lock()
	runs := len(store.order)
	store.mu.Unlock()
	if runs != 2 {
		t.Fatalf("runs = %d, want 2", runs)
	}
	if n, err := worker.Reconcile(context.Background(), time.Now().Add(-time.Hour), 10); err != nil || n != 0 {
		t.Fatalf("second Reconcile = %d, %v; want 0, nil", n, err)
	}
}
