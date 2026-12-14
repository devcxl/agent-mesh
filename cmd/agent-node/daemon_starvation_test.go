package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
)

type memoryLocalLocks struct {
	mu       sync.Mutex
	held     map[string]bool
	attempts map[string]int
}

func newMemoryLocalLocks() *memoryLocalLocks {
	return &memoryLocalLocks{held: make(map[string]bool), attempts: make(map[string]int)}
}

type memoryLocalLock struct {
	locks *memoryLocalLocks
	path  string
	once  sync.Once
}

func (l *memoryLocalLock) Release() error {
	l.once.Do(func() {
		l.locks.mu.Lock()
		delete(l.locks.held, l.path)
		l.locks.mu.Unlock()
	})
	return nil
}

func (m *memoryLocalLocks) Acquire(path string) (lockHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempts[path]++
	if m.held[path] {
		return nil, lease.ErrLocalLockHeld
	}
	m.held[path] = true
	return &memoryLocalLock{locks: m, path: path}, nil
}

func (m *memoryLocalLocks) Attempts(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempts[path]
}

func TestDaemonLocalLockStarvationExcludesBusyWorktreeAndRunsOtherWork(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	wsID := "11111111-1111-4111-8111-111111111111"
	modelID := "22222222-2222-4222-8222-222222222222"
	wt1 := "33333333-3333-4333-8333-333333333333"
	wt2 := "44444444-4444-4444-8444-444444444444"
	sWaiter := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	sSameWT := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sOtherWT := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	makeWork := func(sessionID, worktreeID, path string, kind sessionWorkKind) sessionWork {
		return sessionWork{
			SessionID: sessionID, WorkspaceID: wsID, WorktreeID: worktreeID,
			WorktreePath: path, ModelID: modelID, Kind: kind,
			ApprovalBatchID: "batch-waiter",
		}
	}
	items := []sessionWork{
		makeWork(sWaiter, wt1, dir1, workKindApprovalResume),
		makeWork(sSameWT, wt1, dir1, workKindPendingTurn),
		makeWork(sOtherWT, wt2, dir2, workKindPendingTurn),
	}

	var (
		mu                 sync.Mutex
		exclusionSnapshots [][]string
		pendingWT1Returned bool
		delivered          = make(map[string]bool)
	)
	discovery := funcDiscovery(func(ctx context.Context, _, _ int32, excludeSessions, excludeWorktrees []string) ([]sessionWork, error) {
		mu.Lock()
		exclusionSnapshots = append(exclusionSnapshots, append([]string(nil), excludeWorktrees...))
		mu.Unlock()
		excludedSession := func(id string) bool {
			for _, v := range excludeSessions {
				if v == id {
					return true
				}
			}
			return false
		}
		excludedWorktree := func(id string) bool {
			for _, v := range excludeWorktrees {
				if v == id {
					return true
				}
			}
			return false
		}
		mu.Lock()
		for _, item := range items {
			if delivered[item.SessionID] || excludedSession(item.SessionID) || excludedWorktree(item.WorktreeID) {
				continue
			}
			delivered[item.SessionID] = true
			if item.SessionID == sSameWT {
				pendingWT1Returned = true
			}
			mu.Unlock()
			return []sessionWork{item}, nil
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
			return nil, nil
		}
	})

	locks := newMemoryLocalLocks()
	waiterStarted := make(chan struct{})
	releaseWaiter := make(chan struct{})
	otherDone := make(chan struct{})
	sameDone := make(chan struct{})
	var otherOnce, sameOnce, waiterOnce sync.Once
	var leaseTokens atomic.Int64

	status := newDaemonStatusStore("node-test", "1.0.0", "v1", 2, time.Now)
	cfg := &Config{LeaseSeconds: 60, ExecutionTimeoutSeconds: 300, StateDir: t.TempDir()}
	worker := newDaemonWorker(daemonWorkerConfig{
		Config:  cfg,
		Status:  status,
		Clients: &hubClientFactory{hubURL: "http://127.0.0.1:1"},
		AcquireLocal: func(path string) (lockHandle, error) {
			return locks.Acquire(path)
		},
		NewGuard: func(lease.Config) (workLease, error) {
			return &fakeWorkLease{nextToken: leaseTokens.Add(1) + 10}, nil
		},
		BuildEngine: func(_ context.Context, work sessionWork, _ workLease) (turnEngine, func(), error) {
			return &workerScriptedEngine{runFn: func(ctx context.Context) (*runtime.TurnResult, error) {
				switch work.SessionID {
				case sWaiter:
					waiterOnce.Do(func() { close(waiterStarted) })
					select {
					case <-releaseWaiter:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case sSameWT:
					sameOnce.Do(func() { close(sameDone) })
				case sOtherWT:
					otherOnce.Do(func() { close(otherDone) })
				}
				return &runtime.TurnResult{MessageID: uuid.New(), State: runtime.StateDone}, nil
			}}, func() {}, nil
		},
		Control: func(string, string) daemonSessionControl {
			return &fakeSessionControl{claimResult: claimResult{Claimed: true, Reason: "claimed"}}
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
		RetryInitial:      10 * time.Millisecond,
		RetryMax:          50 * time.Millisecond,
		LocalLockCooldown: 50 * time.Millisecond,
	})

	d, err := newDaemon(daemonConfig{
		Discovery:      discovery,
		Worker:         worker,
		Status:         status,
		MaxSessions:    2,
		WaitSeconds:    1,
		RetryInitial:   10 * time.Millisecond,
		RetryMax:       50 * time.Millisecond,
		DuplicateDelay: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	select {
	case <-waiterStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter session never started")
	}
	select {
	case <-otherDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runnable work on W2 was starved by the local lock on W1")
	}
	mu.Lock()
	if pendingWT1Returned {
		mu.Unlock()
		t.Fatal("discovery returned the same-worktree pending session while W1 was locally busy")
	}
	foundExclusion := false
	for _, call := range exclusionSnapshots {
		for _, id := range call {
			if id == wt1 {
				foundExclusion = true
			}
		}
	}
	mu.Unlock()
	if !foundExclusion {
		t.Fatal("WaitForWork was not called with exclude_worktree_ids containing W1")
	}
	if got := locks.Attempts(cfg.LocalLockPath(wt1)); got != 1 {
		t.Fatalf("local lock attempts on W1 while waiter active = %d, want 1 (no busy loop)", got)
	}

	// Release the waiter; the same-worktree pending session must eventually run.
	close(releaseWaiter)
	select {
	case <-sameDone:
	case <-time.After(5 * time.Second):
		t.Fatal("same-worktree pending session never ran after the waiter finished")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("daemon Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop")
	}
}
