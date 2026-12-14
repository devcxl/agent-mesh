package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// TestDaemonWorkerPublishesLiveFencingToRegistry proves a resident daemon
// worker registers its worktree path and live lease fence while the turn is
// running, exposes it to the restore resolver, and clears the active lease
// after the worker finishes while keeping the persisted path for later restores.
func TestDaemonWorkerPublishesLiveFencingToRegistry(t *testing.T) {
	stateDir := t.TempDir()
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	h := newWorkerHarness(t)
	h.worker.worktrees = registry
	work := queuedWork()
	work.WorktreePath = t.TempDir()

	started := make(chan struct{})
	release := make(chan struct{})
	h.engine.runFn = func(ctx context.Context) (*runtime.TurnResult, error) {
		close(started)
		select {
		case <-release:
			return &runtime.TurnResult{MessageID: uuid.New(), State: runtime.StateDone}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	done := make(chan struct{})
	go func() {
		h.runWork(work)
		close(done)
	}()
	<-started

	path, err := registry.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7)
	if err != nil || path != work.WorktreePath {
		t.Fatalf("live resolve = %q err=%v, want %q", path, err, work.WorktreePath)
	}
	if _, err := registry.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 6); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("mismatched fence error = %v, want ErrStaleFencing", err)
	}
	if _, err := registry.ResolveRestoreTarget(work.WorktreeID, "another-session", 7); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("wrong session error = %v, want ErrWrongWorktree", err)
	}

	close(release)
	<-done
	if _, err := registry.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("released fence error = %v, want ErrFencingExpired", err)
	}
	path, err = registry.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 0)
	if err != nil || path != work.WorktreePath {
		t.Fatalf("idle resolve after worker = %q err=%v", path, err)
	}

	restarted, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	path, err = restarted.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 0)
	if err != nil || path != work.WorktreePath {
		t.Fatalf("persisted path resolve after daemon restart = %q err=%v", path, err)
	}
	if _, err := restarted.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("restarted stale fence error = %v, want ErrFencingExpired", err)
	}
	if _, err := restarted.ResolveRestoreTarget("wt-missing", work.SessionID, 0); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("missing worktree error = %v, want ErrWrongWorktree", err)
	}
}
