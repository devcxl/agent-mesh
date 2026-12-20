package lease

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeMetrics struct {
	mu     sync.Mutex
	active []int64
}

func (m *fakeMetrics) RecordActiveLease(_ context.Context, _ string, active int64) {
	m.mu.Lock()
	m.active = append(m.active, active)
	m.mu.Unlock()
}

func (m *fakeMetrics) snapshot() []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int64(nil), m.active...)
}

type fakeHub struct {
	mu            sync.Mutex
	nextToken     int64
	acquireCalls  int
	renewCalls    int
	releaseCalls  int
	forceStale    bool
	acquireResult *AcquireResult
	renewReason   string
	renewErr      error
	lastAcquire   AcquireRequest
}

func (f *fakeHub) AcquireWorktreeLease(_ context.Context, req AcquireRequest) (AcquireResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquireCalls++
	f.lastAcquire = req
	if f.acquireResult != nil {
		return *f.acquireResult, nil
	}
	if req.ExpectedFencingToken != nil && *req.ExpectedFencingToken != f.nextToken {
		return AcquireResult{Acquired: false, Reason: "stale_fencing_token"}, nil
	}
	f.nextToken++
	return AcquireResult{
		Acquired:            true,
		FencingToken:        f.nextToken,
		LeaseExpiresAt:      time.Now().Add(60 * time.Second),
		ExecutionDeadlineAt: time.Now().Add(300 * time.Second),
		Reason:              "acquired",
	}, nil
}

func (f *fakeHub) RenewWorktreeLease(_ context.Context, req RenewRequest) (RenewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewCalls++
	if f.renewErr != nil {
		return RenewResult{}, f.renewErr
	}
	if f.renewReason != "" {
		return RenewResult{Renewed: false, Reason: f.renewReason}, nil
	}
	token := req.FencingToken
	if f.forceStale {
		token++
	}
	return RenewResult{
		Renewed:             true,
		FencingToken:        token,
		LeaseExpiresAt:      time.Now().Add(60 * time.Second),
		ExecutionDeadlineAt: time.Now().Add(300 * time.Second),
		Reason:              "renewed",
	}, nil
}

func (f *fakeHub) ReleaseWorktreeLease(_ context.Context, _ ReleaseRequest) (ReleaseResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	return ReleaseResult{Released: true, Reason: "released"}, nil
}

func newTestGuard(t *testing.T, hub *fakeHub) *Guard {
	t.Helper()
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)
	return g
}

func TestGuard_RecordsLeaseLifecycle(t *testing.T) {
	hub := &fakeHub{}
	metrics := &fakeMetrics{}
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
		Metrics:                 metrics,
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, err := g.Renew(context.Background()); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := g.Release(context.Background()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	got := metrics.snapshot()
	want := []int64{1, 1, 0}
	if len(got) != len(want) {
		t.Fatalf("active lease samples = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("active lease samples = %v, want %v", got, want)
		}
	}
}

func TestGuard_DoubleAcquireRejected(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)

	tok, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if tok != 1 {
		t.Fatalf("first token = %d, want 1", tok)
	}
	again, err := g.Acquire(context.Background())
	if err == nil {
		t.Fatal("second Acquire succeeded, want error")
	}
	if again != tok {
		t.Fatalf("second Acquire token = %d, want held token %d", again, tok)
	}
	if hub.acquireCalls != 1 {
		t.Fatalf("hub acquire calls = %d, want 1 (double acquire must not hit Hub)", hub.acquireCalls)
	}
}

func TestGuard_TokenMonotonicityAcrossRelease(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)

	tok1, err := g.Acquire(context.Background())
	if err != nil || tok1 != 1 {
		t.Fatalf("first Acquire = (%d, %v)", tok1, err)
	}
	if err := g.Release(context.Background()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if g.Held() {
		t.Fatal("guard still held after Release")
	}
	tok2, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	if tok2 != 2 {
		t.Fatalf("second token = %d, want 2", tok2)
	}
	if tok2 <= tok1 {
		t.Fatalf("token did not advance: %d -> %d", tok1, tok2)
	}
}

func TestGuard_ExpectFencingTokenAdvancesAcquire(t *testing.T) {
	hub := &fakeHub{nextToken: 4}
	g := newTestGuard(t, hub)
	if err := g.ExpectFencingToken(4); err != nil {
		t.Fatalf("ExpectFencingToken: %v", err)
	}
	tok, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if tok != 5 {
		t.Fatalf("token = %d, want 5", tok)
	}
	hub.mu.Lock()
	expected := hub.lastAcquire.ExpectedFencingToken
	hub.mu.Unlock()
	if expected == nil || *expected != 4 {
		t.Fatalf("acquire expected token = %v, want 4", expected)
	}
}

func TestGuard_ExpectFencingTokenValidation(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)
	if err := g.ExpectFencingToken(0); err == nil {
		t.Fatal("expected error for zero token")
	}
	if err := g.ExpectFencingToken(3); err != nil {
		t.Fatalf("ExpectFencingToken(3): %v", err)
	}
	if err := g.ExpectFencingToken(4); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("ExpectFencingToken(4) error = %v, want stale", err)
	}
}

func TestGuard_RejectsNonMonotonicToken(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if err := g.Release(context.Background()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// Hub now claims the same epoch again; the guard must refuse to regress.
	hub.acquireResult = &AcquireResult{Acquired: true, FencingToken: 1}
	if _, err := g.Acquire(context.Background()); err == nil {
		t.Fatal("Acquire accepted a non-monotonic token")
	}
}

func TestGuard_ResetForNextTurnStartsWithUnsetExpectedToken(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)

	tok1, err := g.Acquire(context.Background())
	if err != nil || tok1 != 1 {
		t.Fatalf("first Acquire = (%d, %v)", tok1, err)
	}
	if err := g.Release(context.Background()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	g.ResetForNextTurn()
	if g.Held() {
		t.Fatal("guard still held after ResetForNextTurn")
	}
	if got := g.FencingToken(); got != 0 {
		t.Fatalf("fencing token after reset = %d, want 0", got)
	}

	tok2, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	if tok2 != 2 {
		t.Fatalf("second token = %d, want 2", tok2)
	}
	hub.mu.Lock()
	expected := hub.lastAcquire.ExpectedFencingToken
	hub.mu.Unlock()
	if expected != nil {
		t.Fatalf("Acquire after reset sent expected token %d, want nil", *expected)
	}
}

func TestGuard_RenewRequiresHeldLease(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)
	if _, err := g.Renew(context.Background()); err == nil {
		t.Fatal("Renew succeeded without a held lease")
	}
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	tok, err := g.Renew(context.Background())
	if err != nil || tok != 1 {
		t.Fatalf("Renew = (%d, %v)", tok, err)
	}
}

func TestGuard_HeartbeatRenews(t *testing.T) {
	hub := &fakeHub{}
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		RenewInterval:           5 * time.Millisecond,
		ExecutionTimeoutSeconds: 300,
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.StartHeartbeat(ctx)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		n := hub.renewCalls
		hub.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	g.StopHeartbeat()
	hub.mu.Lock()
	n := hub.renewCalls
	hub.mu.Unlock()
	if n == 0 {
		t.Fatal("heartbeat did not renew the lease")
	}
}

func TestLocalLock_ExcludesConcurrentHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worktree.lock")
	first, err := AcquireLocal(path)
	if err != nil {
		t.Fatalf("first AcquireLocal: %v", err)
	}
	t.Cleanup(func() { _ = first.Release() })

	if second, err := AcquireLocal(path); err == nil {
		_ = second.Release()
		t.Fatal("second AcquireLocal succeeded while first held the lock")
	}
	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	third, err := AcquireLocal(path)
	if err != nil {
		t.Fatalf("AcquireLocal after release: %v", err)
	}
	_ = third.Release()
}

func TestNewOwnerID_ProcessUnique(t *testing.T) {
	a, err := NewOwnerID()
	if err != nil {
		t.Fatalf("NewOwnerID: %v", err)
	}
	b, err := NewOwnerID()
	if err != nil {
		t.Fatalf("NewOwnerID: %v", err)
	}
	if a == b {
		t.Fatalf("owner ids are not unique: %q", a)
	}
	if len(a) > maxOwnerIDLen {
		t.Fatalf("owner id too long: %d", len(a))
	}
}

func TestRenewIntervalForTracksShortLease(t *testing.T) {
	cases := []struct {
		leaseSeconds int32
		want         time.Duration
	}{
		{leaseSeconds: 90, want: 20 * time.Second},
		{leaseSeconds: 60, want: 20 * time.Second},
		{leaseSeconds: 30, want: 10 * time.Second},
		{leaseSeconds: 9, want: 3 * time.Second},
		{leaseSeconds: 1, want: 333333333 * time.Nanosecond},
	}
	for _, tc := range cases {
		if got := renewIntervalFor(tc.leaseSeconds); got != tc.want {
			t.Fatalf("renewIntervalFor(%d) = %s, want %s", tc.leaseSeconds, got, tc.want)
		}
	}
}

func TestGuard_AcquireStartsHeartbeat(t *testing.T) {
	hub := &fakeHub{}
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		RenewInterval:           5 * time.Millisecond,
		ExecutionTimeoutSeconds: 300,
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		n := hub.renewCalls
		hub.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("Acquire did not start the heartbeat")
}

func TestGuard_AcquirePassesIdempotencyKey(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	hub.mu.Lock()
	key := hub.lastAcquire.IdempotencyKey
	hub.mu.Unlock()
	if key == "" {
		t.Fatal("Acquire did not send an idempotency key")
	}
	if len(key) > 160 {
		t.Fatalf("idempotency key too long: %d", len(key))
	}
}

func TestGuard_TerminalRenewClearsHeldAndNotifies(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)
	lost := make(chan error, 2)
	g.cfg.OnLeaseLost = func(err error) { lost <- err }

	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	hub.mu.Lock()
	hub.renewReason = "expired"
	hub.mu.Unlock()

	if _, err := g.Renew(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew error = %v, want ErrLeaseLost", err)
	}
	if g.Held() {
		t.Fatal("guard still reports held after terminal renew failure")
	}
	select {
	case err := <-lost:
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("OnLeaseLost error = %v", err)
		}
	default:
		t.Fatal("OnLeaseLost was not invoked")
	}
	// A second terminal failure must not invoke the callback twice.
	if _, err := g.Renew(context.Background()); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("Renew after loss = %v, want ErrLeaseNotHeld", err)
	}
	select {
	case err := <-lost:
		t.Fatalf("OnLeaseLost invoked twice: %v", err)
	default:
	}
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestGuard_RenewTransportErrorExpiresLocallyAtLeaseExpiry(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &testClock{now: start}
	hub := &fakeHub{
		acquireResult: &AcquireResult{
			Acquired:            true,
			FencingToken:        1,
			LeaseExpiresAt:      start.Add(60 * time.Second),
			ExecutionDeadlineAt: start.Add(5 * time.Minute),
			Reason:              "acquired",
		},
	}
	lost := make(chan error, 2)
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		RenewInterval:           time.Hour,
		ExecutionTimeoutSeconds: 300,
		Now:                     clock.Now,
		OnLeaseLost:             func(err error) { lost <- err },
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	hub.mu.Lock()
	hub.renewErr = errors.New("network unreachable")
	hub.mu.Unlock()

	// Before expiry a transport error keeps local ownership so the heartbeat
	// can recover once the network returns.
	clock.Advance(30 * time.Second)
	if _, err := g.Renew(context.Background()); err == nil {
		t.Fatal("Renew succeeded despite transport error")
	}
	if !g.Held() {
		t.Fatal("guard dropped held state before local lease expiry")
	}
	select {
	case err := <-lost:
		t.Fatalf("OnLeaseLost fired early: %v", err)
	default:
	}

	// Once the Hub-reported lease expiry passes, local ownership must drop even
	// though the transport still cannot reach the Hub.
	clock.Advance(31 * time.Second)
	if _, err := g.Renew(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew after local expiry error = %v, want ErrLeaseLost", err)
	}
	if g.Held() {
		t.Fatal("guard still reports held after local lease expiry")
	}
	select {
	case err := <-lost:
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("OnLeaseLost error = %v, want ErrLeaseLost", err)
		}
	default:
		t.Fatal("OnLeaseLost was not invoked on local lease expiry")
	}
	// Do not invoke OnLeaseLost twice for the same epoch.
	if _, err := g.Renew(context.Background()); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("Renew after loss = %v, want ErrLeaseNotHeld", err)
	}
	select {
	case err := <-lost:
		t.Fatalf("OnLeaseLost invoked twice: %v", err)
	default:
	}
}

func TestGuard_HeartbeatWatchdogExpiresLeaseOnExecutionDeadline(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &testClock{now: start}
	hub := &fakeHub{
		acquireResult: &AcquireResult{
			Acquired:            true,
			FencingToken:        1,
			LeaseExpiresAt:      start.Add(10 * time.Minute),
			ExecutionDeadlineAt: start.Add(60 * time.Second),
			Reason:              "acquired",
		},
	}
	lost := make(chan error, 1)
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		RenewInterval:           5 * time.Millisecond,
		ExecutionTimeoutSeconds: 300,
		Now:                     clock.Now,
		OnLeaseLost:             func(err error) { lost <- err },
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	hub.mu.Lock()
	hub.renewErr = errors.New("network unreachable")
	hub.mu.Unlock()
	clock.Advance(61 * time.Second)

	select {
	case err := <-lost:
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("OnLeaseLost error = %v, want ErrLeaseLost", err)
		}
	case <-time.After(time.Second):
		t.Fatal("heartbeat watchdog did not expire the lease at execution deadline")
	}
	if g.Held() {
		t.Fatal("guard still reports held after execution deadline expiry")
	}
}

func TestGuard_HeartbeatRestartsAfterRenewLossExit(t *testing.T) {
	hub := &fakeHub{}
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		RenewInterval:           5 * time.Millisecond,
		ExecutionTimeoutSeconds: 300,
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	hub.mu.Lock()
	hub.renewReason = "expired"
	hub.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for g.Held() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if g.Held() {
		t.Fatal("guard still held after terminal renew failure")
	}
	hub.mu.Lock()
	hub.renewReason = ""
	before := hub.renewCalls
	hub.mu.Unlock()

	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("re-Acquire: %v", err)
	}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		n := hub.renewCalls
		hub.mu.Unlock()
		if n > before {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("heartbeat did not restart after a previous loop exited on lease loss")
}

func TestGuard_HeartbeatClearsStateWhenContextCancelled(t *testing.T) {
	hub := &fakeHub{}
	g, err := NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		RenewInterval:           5 * time.Millisecond,
		ExecutionTimeoutSeconds: 300,
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := g.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	cancel()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		active := g.heartbeatCancel != nil || g.heartbeatDone != nil
		g.mu.Unlock()
		if !active {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("heartbeat state was not cleared after context cancellation")
}

func TestGuard_StaleRenewFencingTokenClearsHeld(t *testing.T) {
	hub := &fakeHub{}
	g := newTestGuard(t, hub)
	if _, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	hub.mu.Lock()
	hub.forceStale = true
	hub.mu.Unlock()
	if _, err := g.Renew(context.Background()); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("Renew error = %v, want ErrStaleFencingToken", err)
	}
	if g.Held() {
		t.Fatal("guard still reports held after stale fencing token")
	}
}
