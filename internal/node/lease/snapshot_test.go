package lease

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestGuard_SnapshotAndLifecycleNotificationsAcrossReleaseReacquire(t *testing.T) {
	hub := &fakeHub{}
	var (
		mu        sync.Mutex
		snapshots []Snapshot
	)
	var g *Guard
	var err error
	g, err = NewGuard(Config{
		Client:                  hub,
		WorktreeID:              "11111111-1111-4111-8111-111111111111",
		SessionID:               "22222222-2222-4222-8222-222222222222",
		OwnerID:                 "test-node-1",
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
		OnLeaseChange: func(s Snapshot) {
			// Callbacks run outside the guard lock and may read Snapshot.
			_ = g.Snapshot()
			mu.Lock()
			snapshots = append(snapshots, s)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	t.Cleanup(g.StopHeartbeat)

	tok1, err := g.Acquire(context.Background())
	if err != nil || tok1 != 1 {
		t.Fatalf("first Acquire = (%d, %v)", tok1, err)
	}
	snap := g.Snapshot()
	if !snap.Held || snap.FencingToken != 1 || snap.SessionID != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("snapshot after acquire = %+v", snap)
	}
	if snap.LeaseExpiresAt.IsZero() {
		t.Fatal("snapshot missing lease expiry")
	}

	if err := g.Release(context.Background()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	released := g.Snapshot()
	if released.Held || released.FencingToken != 1 {
		t.Fatalf("snapshot after release = %+v, want held=false token=1", released)
	}

	tok2, err := g.Acquire(context.Background())
	if err != nil || tok2 != 2 {
		t.Fatalf("second Acquire = (%d, %v)", tok2, err)
	}
	reacquired := g.Snapshot()
	if !reacquired.Held || reacquired.FencingToken != 2 {
		t.Fatalf("snapshot after reacquire = %+v, want held=true token=2", reacquired)
	}

	if _, err := g.Renew(context.Background()); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	g.ResetForNextTurn()
	reset := g.Snapshot()
	if reset.Held || reset.FencingToken != 0 {
		t.Fatalf("snapshot after reset = %+v, want held=false token=0", reset)
	}

	mu.Lock()
	got := append([]Snapshot(nil), snapshots...)
	mu.Unlock()
	if len(got) < 5 {
		t.Fatalf("lifecycle notifications = %d, want at least acquire/release/acquire/renew/reset: %+v", len(got), got)
	}
	seenHeldTokens := map[int64]bool{}
	for _, s := range got {
		if s.Held {
			seenHeldTokens[s.FencingToken] = true
		}
	}
	if !seenHeldTokens[1] || !seenHeldTokens[2] {
		t.Fatalf("notifications did not expose both epochs 1 and 2: %+v", got)
	}
	if got[0].SessionID != "22222222-2222-4222-8222-222222222222" || got[0].WorktreeID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("snapshot identity = %+v", got[0])
	}
	if time.Since(got[0].LeaseExpiresAt) > time.Minute+5*time.Second {
		t.Fatalf("snapshot expiry = %s, not a live renewal window", got[0].LeaseExpiresAt)
	}
}
