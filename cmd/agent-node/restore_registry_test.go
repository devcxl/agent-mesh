package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// TestDaemonWorkerPublishesLiveFencingToRegistry proves a resident daemon
// worker registers its trusted worktree path and publishes live lease state via
// the shared leaseStateTracker while the turn is running, expires the fence on
// release, and keeps the persisted trusted path/session identity for later
// idle restores after restart.
func TestDaemonWorkerPublishesLiveFencingToRegistry(t *testing.T) {
	stateDir := t.TempDir()
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	tracker := newLeaseStateTracker()
	h := newWorkerHarness(t)
	h.worker.worktrees = registry
	h.worker.leaseStates = tracker
	work := queuedWork()
	work.WorktreePath = newRestoreRepo(t).dir
	identity, err := gitops.InspectWorktree(context.Background(), work.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := identity.Root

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

	resolver := newDaemonLeaseResolver(registry, tracker)
	path, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7)
	if err != nil || path != wantPath {
		t.Fatalf("live resolve = %q err=%v, want %q", path, err, wantPath)
	}
	if _, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 6); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("mismatched fence error = %v, want ErrStaleFencing", err)
	}
	if _, err := resolver.ResolveRestoreTarget(work.WorktreeID, "another-session", 7); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("wrong session error = %v, want ErrWrongWorktree", err)
	}

	// Simulate the real guard's release callback when the worker parks.
	h.mu.Lock()
	cfg := h.guardConfigs[len(h.guardConfigs)-1]
	h.mu.Unlock()
	if cfg.OnLeaseChange == nil {
		t.Fatal("daemon worker did not wire OnLeaseChange")
	}
	cfg.OnLeaseChange(lease.Snapshot{WorktreeID: work.WorktreeID, SessionID: work.SessionID, Held: false, FencingToken: 7})
	close(release)
	<-done

	if _, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("released fence error = %v, want ErrFencingExpired", err)
	}
	path, err = resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 0)
	if err != nil || path != wantPath {
		t.Fatalf("idle resolve after worker = %q err=%v want=%q", path, err, wantPath)
	}

	restarted, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	restartedResolver := newDaemonLeaseResolver(restarted, newLeaseStateTracker())
	path, err = restartedResolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 0)
	if err != nil || path != wantPath {
		t.Fatalf("persisted path resolve after daemon restart = %q err=%v want=%q", path, err, wantPath)
	}
	if _, err := restartedResolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("restarted stale fence error = %v, want ErrFencingExpired", err)
	}
	if _, err := restartedResolver.ResolveRestoreTarget("wt-missing", work.SessionID, 0); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("missing worktree error = %v, want ErrWrongWorktree", err)
	}
}

func mustTrustedTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Restore Test", "GIT_AUTHOR_EMAIL=restore-test@example.invalid",
			"GIT_COMMITTER_NAME=Restore Test", "GIT_COMMITTER_EMAIL=restore-test@example.invalid",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "tracked.txt")
	run("commit", "-q", "-m", "init")
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(resolved)
}
