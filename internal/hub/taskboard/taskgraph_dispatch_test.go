package taskboard

import (
	"context"
	"errors"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"sync"
	"testing"
	"time"
)

// fakeDispatchRunner records dispatch passes without touching PostgreSQL.
type fakeDispatchRunner struct {
	mu     sync.Mutex
	calls  int
	limits []int
	report DispatchReport
	err    error
	onCall func()
}

func (f *fakeDispatchRunner) DispatchAllQueued(_ context.Context, limit int) (DispatchReport, error) {
	f.mu.Lock()
	f.calls++
	f.limits = append(f.limits, limit)
	report, err := f.report, f.err
	hook := f.onCall
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return report, err
}

func (f *fakeDispatchRunner) snapshot() (int, []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]int(nil), f.limits...)
}

func TestNewQueueDispatcherRequiresRunner(t *testing.T) {
	if _, err := NewQueueDispatcher(nil, QueueDispatcherConfig{}); err == nil {
		t.Fatal("expected error for nil runner")
	}
}

func TestQueueDispatcherDefaults(t *testing.T) {
	d, err := NewQueueDispatcher(&fakeDispatchRunner{}, QueueDispatcherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Interval() != DefaultQueueDispatchInterval {
		t.Fatalf("interval = %s, want %s", d.Interval(), DefaultQueueDispatchInterval)
	}
	if d.batch != DefaultQueueDispatchBatch {
		t.Fatalf("batch = %d, want %d", d.batch, DefaultQueueDispatchBatch)
	}
}

func TestQueueDispatcherDispatchOnceReportsFailures(t *testing.T) {
	sessionID, taskID := connectx.NewUUIDv7(), connectx.NewUUIDv7()
	runner := &fakeDispatchRunner{report: DispatchReport{
		Claimed:  []DispatchResult{{SessionID: connectx.NewUUIDv7(), TaskID: connectx.NewUUIDv7(), Status: "active"}},
		Failures: []DispatchFailure{{SessionID: sessionID, TaskID: taskID, Reason: "device_offline"}},
	}}
	d, err := NewQueueDispatcher(runner, QueueDispatcherConfig{Interval: time.Hour, BatchSize: 7})
	if err != nil {
		t.Fatal(err)
	}
	report, err := d.DispatchOnce(context.Background())
	if err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	if len(report.Claimed) != 1 || len(report.Failures) != 1 {
		t.Fatalf("report = %+v", report)
	}
	calls, limits := runner.snapshot()
	if calls != 1 || len(limits) != 1 || limits[0] != 7 {
		t.Fatalf("calls=%d limits=%v", calls, limits)
	}
}

func TestQueueDispatcherRunImmediateTickAndGracefulStop(t *testing.T) {
	reached := make(chan struct{}, 8)
	runner := &fakeDispatchRunner{onCall: func() {
		select {
		case reached <- struct{}{}:
		default:
		}
	}}
	d, err := NewQueueDispatcher(runner, QueueDispatcherConfig{Interval: 5 * time.Millisecond, BatchSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	// The first pass runs immediately, before the first tick.
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher did not run immediately")
	}
	// At least one ticker pass must follow.
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher did not run on tick")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful stop returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher did not stop on cancel")
	}

	before, _ := runner.snapshot()
	time.Sleep(20 * time.Millisecond)
	after, _ := runner.snapshot()
	if after != before {
		t.Fatalf("dispatcher kept running after cancel: %d -> %d", before, after)
	}
}

func TestQueueDispatcherRunCanceledContextIsNoop(t *testing.T) {
	runner := &fakeDispatchRunner{}
	d, err := NewQueueDispatcher(runner, QueueDispatcherConfig{Interval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.Run(ctx); err != nil {
		t.Fatalf("Run(canceled) = %v, want nil", err)
	}
	if calls, _ := runner.snapshot(); calls != 0 {
		t.Fatalf("canceled dispatcher dispatched %d times", calls)
	}
}

func TestQueueDispatcherSurvivesPassErrors(t *testing.T) {
	var once sync.Once
	reachedSecond := make(chan struct{})
	runner := &fakeDispatchRunner{err: errors.New("transient database error")}
	runner.onCall = func() {
		calls, _ := runner.snapshot()
		if calls >= 2 {
			once.Do(func() { close(reachedSecond) })
		}
	}
	d, err := NewQueueDispatcher(runner, QueueDispatcherConfig{Interval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = d.Run(ctx) }()

	select {
	case <-reachedSecond:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher stopped after a failed pass")
	}
}
