package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type fakeQueueSink struct {
	mu     sync.Mutex
	points map[string]int64
	hubUp  []int64
}

func newFakeQueueSink() *fakeQueueSink {
	return &fakeQueueSink{points: make(map[string]int64)}
}

func (f *fakeQueueSink) RecordQueueBacklog(_ context.Context, queue, state string, size int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.points[queue+"/"+state] = size
}

func (f *fakeQueueSink) RecordHubUp(_ context.Context, up int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hubUp = append(f.hubUp, up)
}

func (f *fakeQueueSink) snapshot() (map[string]int64, []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	points := make(map[string]int64, len(f.points))
	for k, v := range f.points {
		points[k] = v
	}
	return points, append([]int64(nil), f.hubUp...)
}

func newTestQueueCollector(sink queueMetricsSink) *queueDepthCollector {
	return &queueDepthCollector{
		sink:     sink,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		interval: time.Hour,
		timeout:  time.Second,
	}
}

func TestQueueDepthCollectorRecordsAllGauges(t *testing.T) {
	sink := newFakeQueueSink()
	c := newTestQueueCollector(sink)
	c.scrape = func(context.Context) (queueDepthSnapshot, error) {
		return queueDepthSnapshot{
			tagQueued:            1,
			tagRunning:           2,
			tagFailed:            3,
			memoryQueued:         4,
			memoryRunning:        5,
			memoryFailed:         6,
			memoryDeadLetter:     7,
			sessionsQueued:       8,
			delegationDeadLetter: 9,
		}, nil
	}

	c.collectOnce(context.Background())

	points, hubUp := sink.snapshot()
	want := map[string]int64{
		"tag_classification/queued":     1,
		"tag_classification/running":    2,
		"tag_classification/failed":     3,
		"memory_extraction/queued":      4,
		"memory_extraction/running":     5,
		"memory_extraction/failed":      6,
		"memory_extraction/dead_letter": 7,
		"session_dispatch/queued":       8,
		"delegation/dead_letter":        9,
	}
	for key, value := range want {
		if got := points[key]; got != value {
			t.Errorf("%s = %d, want %d", key, got, value)
		}
	}
	if len(hubUp) != 1 || hubUp[0] != 1 {
		t.Fatalf("hub up recordings = %v, want [1]", hubUp)
	}
}

func TestQueueDepthCollectorSwallowsScrapeErrors(t *testing.T) {
	sink := newFakeQueueSink()
	c := newTestQueueCollector(sink)
	c.scrape = func(context.Context) (queueDepthSnapshot, error) {
		return queueDepthSnapshot{}, errors.New("db unavailable")
	}

	c.collectOnce(context.Background())

	points, hubUp := sink.snapshot()
	if len(points) != 0 {
		t.Fatalf("scrape error recorded queue gauges: %+v", points)
	}
	if len(hubUp) != 1 || hubUp[0] != 1 {
		t.Fatalf("hub up recordings = %v, want [1] even when the DB is down", hubUp)
	}
}

func TestQueueDepthCollectorRunStopsOnCancel(t *testing.T) {
	sink := newFakeQueueSink()
	c := newTestQueueCollector(sink)
	c.interval = time.Millisecond
	c.scrape = func(context.Context) (queueDepthSnapshot, error) {
		return queueDepthSnapshot{sessionsQueued: 1}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	deadline := time.After(2 * time.Second)
	for {
		points, _ := sink.snapshot()
		if points["session_dispatch/queued"] == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("collector did not record an initial scrape")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v on cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}
