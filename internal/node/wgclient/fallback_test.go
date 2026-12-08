package wgclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t0 time.Time) *fakeClock { return &fakeClock{now: t0} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeProbe struct {
	mu        sync.Mutex
	last      time.Time
	err       error
	calls     int
	triggers  int
	triggered chan struct{}
}

func (p *fakeProbe) LastHandshake(context.Context) (time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.last, p.err
}

func (p *fakeProbe) TriggerHandshake(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggers++
	if p.triggered != nil {
		select {
		case p.triggered <- struct{}{}:
		default:
		}
	}
	return nil
}

func (p *fakeProbe) setLast(t time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = t
}

func (p *fakeProbe) setErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func (p *fakeProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type recordedChange struct {
	from, to Plane
	reason   string
}

func newTestController(t *testing.T, clock *fakeClock, probe *fakeProbe, changes *[]recordedChange) *FallbackController {
	t.Helper()
	ctrl, err := NewFallbackController(FallbackConfig{
		Probe:                 probe,
		EvaluateInterval:      time.Second,
		FailoverThreshold:     2,
		RecoveryThreshold:     2,
		RecoveryProbeInterval: 30 * time.Second,
		MinDwellTime:          0,
		MaxProbeBackoff:       2 * time.Minute,
		Clock:                 clock.Now,
		OnStateChange: func(change StateChange) {
			if changes != nil {
				*changes = append(*changes, recordedChange{from: change.From, to: change.To, reason: change.Reason})
			}
		},
	})
	if err != nil {
		t.Fatalf("NewFallbackController: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })
	return ctrl
}

func TestFallbackDetectsHandshakeTimeoutAndRecovers(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0.Add(-5 * time.Second)}
	var changes []recordedChange
	ctrl := newTestController(t, clock, probe, &changes)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		ctrl.Evaluate(ctx)
	}
	if got := ctrl.Plane(); got != PlaneDirectWG {
		t.Fatalf("healthy handshake must stay on direct plane, got %s", got)
	}

	// UDP handshake stops refreshing: two unhealthy samples cross the threshold.
	probe.setLast(t0.Add(-2 * time.Minute))
	clock.Advance(5 * time.Second)
	ctrl.Evaluate(ctx)
	if ctrl.Plane() != PlaneDirectWG {
		t.Fatal("single unhealthy sample must not fail over")
	}
	ctrl.Evaluate(ctx)
	if ctrl.Plane() != PlaneFallbackWSS {
		t.Fatalf("expected fallback after %d unhealthy samples, got %s", 2, ctrl.Plane())
	}
	if len(changes) != 1 || changes[0].from != PlaneDirectWG || changes[0].to != PlaneFallbackWSS {
		t.Fatalf("unexpected state changes: %+v", changes)
	}
	if changes[0].reason == "" {
		t.Fatal("state change must carry a reason")
	}

	// Recovery requires RecoveryThreshold healthy probes, spaced by the recovery interval.
	clock.Advance(30 * time.Second)
	probe.setLast(clock.Now().Add(-time.Second))
	ctrl.Evaluate(ctx)
	if ctrl.Plane() != PlaneFallbackWSS {
		t.Fatal("first healthy recovery probe must not switch back")
	}
	clock.Advance(30 * time.Second)
	probe.setLast(clock.Now().Add(-time.Second))
	ctrl.Evaluate(ctx)
	if ctrl.Plane() != PlaneDirectWG {
		t.Fatalf("expected recovery to direct plane, got %s", ctrl.Plane())
	}
	if len(changes) != 2 || changes[1].to != PlaneDirectWG {
		t.Fatalf("unexpected state changes: %+v", changes)
	}
	stats := ctrl.Stats()
	if stats.Transitions != 2 {
		t.Fatalf("expected 2 transitions, got %d", stats.Transitions)
	}
	if probe.triggers < 2 {
		t.Fatalf("expected recovery probes to trigger handshakes, got %d", probe.triggers)
	}
}

func TestFallbackDoesNotFlapUnderMarginalLoss(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0}
	ctrl := newTestController(t, clock, probe, nil)
	ctx := context.Background()

	// Alternate healthy/unhealthy samples: the consecutive-failure counter resets each time.
	for i := 0; i < 20; i++ {
		if i%2 == 0 {
			probe.setLast(time.Time{})
		} else {
			probe.setLast(clock.Now())
		}
		clock.Advance(5 * time.Second)
		ctrl.Evaluate(ctx)
		if got := ctrl.Plane(); got != PlaneDirectWG {
			t.Fatalf("iteration %d: marginal loss must not flap to %s", i, got)
		}
	}
	if stats := ctrl.Stats(); stats.Transitions != 0 {
		t.Fatalf("expected no transitions, got %d", stats.Transitions)
	}
}

func TestFallbackMinDwellSuppressesPrematureFailover(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{} // never handshaked
	ctrl, err := NewFallbackController(FallbackConfig{
		Probe:             probe,
		FailoverThreshold: 1,
		MinDwellTime:      time.Minute,
		Clock:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	ctrl.Evaluate(context.Background())
	if ctrl.Plane() != PlaneDirectWG {
		t.Fatal("dwell time must suppress failover right after startup")
	}
	clock.Advance(time.Minute)
	ctrl.Evaluate(context.Background())
	if ctrl.Plane() != PlaneFallbackWSS {
		t.Fatalf("expected failover after dwell elapsed, got %s", ctrl.Plane())
	}
}

func TestFallbackTransportErrorBypassesDwell(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0}
	var changes []recordedChange
	ctrl, err := NewFallbackController(FallbackConfig{
		Probe:             probe,
		FailoverThreshold: 2,
		MinDwellTime:      time.Hour,
		Clock:             clock.Now,
		OnStateChange: func(change StateChange) {
			changes = append(changes, recordedChange{from: change.From, to: change.To, reason: change.Reason})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	ctrl.ReportTransportError(errors.New("connection refused"))
	if ctrl.Plane() != PlaneDirectWG {
		t.Fatal("single transport error must not fail over")
	}
	ctrl.ReportTransportError(io.ErrUnexpectedEOF)
	if ctrl.Plane() != PlaneFallbackWSS {
		t.Fatalf("transport errors must fail over immediately, got %s", ctrl.Plane())
	}
	if len(changes) != 1 {
		t.Fatalf("expected one state change, got %+v", changes)
	}
}

func TestFallbackRecoveryProbeBackoffCaps(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0}
	ctrl, err := NewFallbackController(FallbackConfig{
		Probe:                 probe,
		FailoverThreshold:     1,
		RecoveryProbeInterval: 10 * time.Second,
		MaxProbeBackoff:       40 * time.Second,
		Clock:                 clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	probe.setLast(time.Time{})
	ctrl.Evaluate(context.Background())
	if ctrl.Plane() != PlaneFallbackWSS {
		t.Fatalf("expected fallback, got %s", ctrl.Plane())
	}

	var observed []time.Duration
	for i := 0; i < 5; i++ {
		next := ctrl.Stats().NextRecoveryProbe
		advance := next.Sub(clock.Now())
		observed = append(observed, advance)
		clock.Advance(advance)
		// still unhealthy: backoff must double until capped
		ctrl.Evaluate(context.Background())
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 40 * time.Second, 40 * time.Second}
	for i := range want {
		if observed[i] != want[i] {
			t.Fatalf("probe %d: expected backoff %s, got %s (all: %v)", i, want[i], observed[i], observed)
		}
	}
}

func TestFallbackControllerStartAndClose(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0, triggered: make(chan struct{}, 1)}
	ctrl := newTestController(t, clock, probe, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ctrl.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := ctrl.Start(ctx); err != nil {
		t.Fatalf("second Start must be a no-op: %v", err)
	}

	deadline := time.After(2 * time.Second)
	for probe.callCount() == 0 {
		select {
		case <-deadline:
			t.Fatal("health loop did not evaluate")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ctrl.Start(ctx); !errors.Is(err, ErrFailoverClosed) {
		t.Fatalf("Start after Close must fail with ErrFailoverClosed, got %v", err)
	}
}

func TestOutboxPreservesIdempotencyAcrossFailover(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0}
	ctrl := newTestController(t, clock, probe, nil)
	ctx := context.Background()

	var deliveries []Plane
	deliver := func(context.Context) error {
		deliveries = append(deliveries, ctrl.Plane())
		if ctrl.Plane() == PlaneDirectWG {
			return io.ErrUnexpectedEOF
		}
		return nil
	}

	if err := ctrl.Send(ctx, "idem-1", []byte(`{"rpc":"finish"}`), deliver); err == nil {
		t.Fatal("expected the direct-plane delivery to fail")
	}
	if got := ctrl.Plane(); got != PlaneDirectWG {
		t.Fatalf("threshold not reached yet, got %s", got)
	}
	if err := ctrl.Send(ctx, "idem-2", []byte(`{"rpc":"heartbeat"}`), deliver); err == nil {
		t.Fatal("expected the second direct-plane delivery to fail")
	}
	if got := ctrl.Plane(); got != PlaneFallbackWSS {
		t.Fatalf("transport failures must trigger failover, got %s", got)
	}
	pending, err := ctrl.PendingCount(ctx)
	if err != nil || pending != 2 {
		t.Fatalf("expected 2 pending idempotent requests, got %d (err=%v)", pending, err)
	}

	var replayed []string
	if err := ctrl.Flush(ctx, func(_ context.Context, item OutboxItem) error {
		replayed = append(replayed, item.Key)
		deliveries = append(deliveries, ctrl.Plane())
		return nil
	}); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	pending, err = ctrl.PendingCount(ctx)
	if err != nil || pending != 0 {
		t.Fatalf("expected outbox drained, got %d (err=%v)", pending, err)
	}
	if len(replayed) != 2 || replayed[0] != "idem-1" || replayed[1] != "idem-2" {
		t.Fatalf("expected ordered replay, got %+v", replayed)
	}
	if len(deliveries) != 4 || deliveries[2] != PlaneFallbackWSS || deliveries[3] != PlaneFallbackWSS {
		t.Fatalf("expected replay on fallback plane, got %+v", deliveries)
	}
}

func TestMemoryOutboxBoundsAndDeduplicates(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	outbox := NewMemoryOutbox(2, clock.Now)
	ctx := context.Background()

	if err := outbox.Enqueue(ctx, OutboxItem{Key: "a", Payload: []byte("1")}); err != nil {
		t.Fatal(err)
	}
	// Re-enqueueing the same key must not duplicate or reorder.
	if err := outbox.Enqueue(ctx, OutboxItem{Key: "a", Payload: []byte("other")}); err != nil {
		t.Fatalf("duplicate enqueue: %v", err)
	}
	if err := outbox.Enqueue(ctx, OutboxItem{Key: "b", Payload: []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if err := outbox.Enqueue(ctx, OutboxItem{Key: "c", Payload: []byte("3")}); !errors.Is(err, ErrOutboxFull) {
		t.Fatalf("expected ErrOutboxFull, got %v", err)
	}
	pending, err := outbox.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].Key != "a" || string(pending[0].Payload) != "1" || pending[1].Key != "b" {
		t.Fatalf("unexpected pending items: %+v", pending)
	}
	if err := outbox.Ack(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	pending, _ = outbox.Pending(ctx)
	if len(pending) != 1 || pending[0].Key != "b" {
		t.Fatalf("unexpected pending items after ack: %+v", pending)
	}
	if err := outbox.Enqueue(ctx, OutboxItem{Key: "c", Payload: []byte("3")}); err != nil {
		t.Fatalf("capacity must be reusable after ack: %v", err)
	}
}

type recordingTransport struct {
	calls  int32
	result string
	err    error
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	atomic.AddInt32(&r.calls, 1)
	if r.err != nil {
		return nil, r.err
	}
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(bytes.NewReader([]byte(r.result))),
		Header:     http.Header{},
		Request:    req,
	}, nil
}

func (r *recordingTransport) callCount() int { return int(atomic.LoadInt32(&r.calls)) }

func TestFailoverRoundTripperSwitchesPlane(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	probe := &fakeProbe{last: t0}
	ctrl := newTestController(t, clock, probe, nil)

	direct := &recordingTransport{err: &net.OpError{Op: "dial", Net: "udp", Err: errors.New("no route")}}
	fallback := &recordingTransport{result: "fallback"}
	rt, err := NewFailoverRoundTripper(ctrl, direct, fallback)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: rt}

	resp, err := client.Get("http://hub.invalid/healthz")
	if err == nil {
		resp.Body.Close()
	}
	if direct.callCount() != 1 || fallback.callCount() != 0 {
		t.Fatalf("first request must use direct plane (direct=%d fallback=%d)", direct.callCount(), fallback.callCount())
	}
	// FailoverThreshold defaults to 2; one more direct failure crosses it.
	resp, err = client.Get("http://hub.invalid/healthz")
	if err == nil {
		resp.Body.Close()
	}
	if ctrl.Plane() != PlaneFallbackWSS {
		t.Fatalf("expected fallback after repeated direct failures, got %s", ctrl.Plane())
	}
	resp, err = client.Get("http://hub.invalid/healthz")
	if err != nil {
		t.Fatalf("fallback request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "fallback" {
		t.Fatalf("unexpected fallback body %q", body)
	}
	if fallback.callCount() != 1 {
		t.Fatalf("expected one fallback call, got %d", fallback.callCount())
	}
}

func TestWGCommandHandshakeProbe(t *testing.T) {
	probe := &WGCommandHandshakeProbe{
		InterfaceName: "wg0",
		Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "wg" || len(args) != 3 || args[0] != "show" || args[1] != "wg0" || args[2] != "latest-handshakes" {
				t.Fatalf("unexpected probe command %s %v", name, args)
			}
			return []byte("peerkey1\t1700000000\npeerkey2\t1700000500\n"), nil
		},
	}
	last, err := probe.LastHandshake(context.Background())
	if err != nil {
		t.Fatalf("LastHandshake: %v", err)
	}
	if last.Unix() != 1700000500 {
		t.Fatalf("expected newest handshake, got %v", last)
	}

	probe.Exec = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("peerkey1\t0\n"), nil
	}
	last, err = probe.LastHandshake(context.Background())
	if err != nil || !last.IsZero() {
		t.Fatalf("expected zero handshake for never-connected peer, got %v err=%v", last, err)
	}

	probe.Exec = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("wg: command not found")
	}
	if _, err := probe.LastHandshake(context.Background()); err == nil {
		t.Fatal("expected probe command failure to surface")
	}
}

func TestHTTPHandshakeProbe(t *testing.T) {
	healthy := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	probe := &HTTPHandshakeProbe{Client: srv.Client(), URL: srv.URL + "/healthz"}
	last, err := probe.LastHandshake(context.Background())
	if err != nil {
		t.Fatalf("LastHandshake: %v", err)
	}
	if last.IsZero() {
		t.Fatal("healthy probe must report a fresh handshake")
	}
	healthy = false
	if _, err := probe.LastHandshake(context.Background()); err == nil {
		t.Fatal("unhealthy probe must return an error")
	}
}

func TestProbeChainFallsBackToHTTPProbe(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	wgProbe := &fakeProbe{err: errors.New("wg: command not found")}
	httpProbe := &fakeProbe{last: t0}
	chain := &ProbeChain{Probes: []HandshakeProbe{wgProbe, httpProbe}}

	last, err := chain.LastHandshake(context.Background())
	if err != nil || !last.Equal(t0) {
		t.Fatalf("chain must report the healthy probe: %v %v", last, err)
	}
	if err := chain.TriggerHandshake(context.Background()); err != nil {
		t.Fatalf("TriggerHandshake: %v", err)
	}
	if wgProbe.triggers != 1 {
		t.Fatalf("expected trigger delegation, got %d", wgProbe.triggers)
	}

	broken := &ProbeChain{Probes: []HandshakeProbe{wgProbe, &fakeProbe{err: errors.New("http probe failed")}}}
	if _, err := broken.LastHandshake(context.Background()); err == nil {
		t.Fatal("chain with only failing probes must return an error")
	}
}
