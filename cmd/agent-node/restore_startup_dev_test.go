//go:build (linux || darwin) && agentmesh_restore_dev

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func seedInterruptedSingleRestore(t *testing.T, cfg *Config, repo restoreRepo, key string) {
	t.Helper()
	store, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	svc := worktreerestore.NewService(worktreeRestoreConfig{
		Store:    store,
		Resolver: newLeaseAwareSingleResolver(cfg.WorktreeID, repo.dir, cfg.SessionID, newLeaseStateTracker()),
		Logger:   hardeningLogger(),
		Fault: func(_ string, step string) error {
			if step == "after_read_tree" {
				panic("simulated process death at " + step)
			}
			return nil
		},
	})
	req := restoreReq(repo, key, 0)
	req.WorktreeID = cfg.WorktreeID
	req.SessionID = cfg.SessionID
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("restore did not crash at after_read_tree")
			}
		}()
		_, _, _ = svc.Restore(context.Background(), req)
	}()
	rec, err := store.Get(key)
	if err != nil {
		t.Fatalf("interrupted record missing: %v", err)
	}
	if rec.Recovery == nil || rec.Result.Stage == worktreerestore.StageFailed || rec.Result.RolledBack {
		t.Fatalf("record is not interrupted: %+v", rec.Result)
	}
}

func TestDevStartupReconcileRunsBeforeExecutionGateAcquired(t *testing.T) {
	repo := newRestoreRepo(t)
	cfg := &Config{
		StateDir:    t.TempDir(),
		WorktreeID:  "wt-1",
		WorktreeDir: repo.dir,
		SessionID:   "session-1",
	}
	key := "startup-idle"
	seedInterruptedSingleRestore(t, cfg, repo, key)

	gate := newWorktreeGate()
	svc, release, err := prepareSingleExecution(context.Background(), cfg, hardeningLogger(), newLeaseStateTracker(), gate)
	if err != nil {
		t.Fatalf("prepareSingleExecution: %v", err)
	}
	if svc == nil || release == nil {
		t.Fatalf("prepareSingleExecution returned svc=%v releaseAcquired=%v", svc, release != nil)
	}
	// The runner owns the acquired execution slot; a restore stays excluded.
	if _, err := gate.TryBeginRestore(); !errors.Is(err, worktreerestore.ErrWorktreeBusy) {
		t.Fatalf("gate not held by returned execution release: %v", err)
	}
	release()
	if restoreRelease, err := gate.TryBeginRestore(); err != nil {
		t.Fatalf("execution gate not released: %v", err)
	} else {
		restoreRelease()
	}

	store, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Result.RolledBack || rec.Result.Stage != worktreerestore.StageFailed || rec.Recovery != nil {
		t.Fatalf("startup reconcile did not roll back interrupted record: %+v", rec.Result)
	}
	assertRepoAtPreRestore(t, repo)
}

func TestDevStartupReconcileBusyFailsClosedWithoutExecutionSlot(t *testing.T) {
	repo := newRestoreRepo(t)
	cfg := &Config{
		StateDir:    t.TempDir(),
		WorktreeID:  "wt-1",
		WorktreeDir: repo.dir,
		SessionID:   "session-1",
	}
	key := "startup-busy"
	seedInterruptedSingleRestore(t, cfg, repo, key)

	gate := newWorktreeGate()
	releaseExec, err := gate.BeginExecution(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	svc, release, err := prepareSingleExecution(context.Background(), cfg, hardeningLogger(), newLeaseStateTracker(), gate)
	if !errors.Is(err, worktreerestore.ErrWorktreeBusy) {
		t.Fatalf("prepareSingleExecution error = %v, want ErrWorktreeBusy", err)
	}
	if svc != nil || release != nil {
		t.Fatalf("busy startup returned svc=%v releaseAcquired=%v, want fail-closed nil results", svc, release != nil)
	}
	// Release only the external execution slot. If startup had acquired its own
	// execution slot despite the reconcile error, TryBeginRestore would still fail.
	releaseExec()
	restoreRelease, err := gate.TryBeginRestore()
	if err != nil {
		t.Fatalf("startup acquired execution slot after reconcile failure: %v", err)
	}
	restoreRelease()

	store, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recovery == nil || rec.Result.Stage == worktreerestore.StageFailed || rec.Result.RolledBack {
		t.Fatalf("busy reconcile mutated interrupted record: %+v", rec.Result)
	}
}

func TestDevStartupReconcileFailureFailsClosedWithoutExecutionSlot(t *testing.T) {
	repo := newRestoreRepo(t)
	cfg := &Config{
		StateDir:    t.TempDir(),
		WorktreeID:  "wt-1",
		WorktreeDir: repo.dir,
		SessionID:   "session-1",
	}
	store, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	key := "startup-unrecoverable"
	rec := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID:     cfg.WorktreeID,
		SessionID:      cfg.SessionID,
		CheckpointID:   "11111111-1111-1111-1111-111111111111",
		TargetTreeSHA:  repo.targetTree,
		TargetHeadSHA:  repo.targetHead,
		IdempotencyKey: key,
	}, time.Now())
	rec.Result.Stage = worktreerestore.StageRestoringGit
	// Missing safety snapshot makes rollback fail, so startup reconciliation
	// must surface an error and fail closed.
	rec.Recovery = &worktreerestore.Recovery{WorktreeDir: repo.dir}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}

	gate := newWorktreeGate()
	svc, release, err := prepareSingleExecution(context.Background(), cfg, hardeningLogger(), newLeaseStateTracker(), gate)
	if err == nil {
		t.Fatal("prepareSingleExecution succeeded despite unrecoverable restore")
	}
	if svc != nil || release != nil {
		t.Fatalf("failed startup returned svc=%v releaseAcquired=%v, want fail-closed nil results", svc, release != nil)
	}
	restoreRelease, gateErr := gate.TryBeginRestore()
	if gateErr != nil {
		t.Fatalf("startup acquired execution slot after reconcile failure: %v", gateErr)
	}
	restoreRelease()

	saved, err := store.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Result.Stage != worktreerestore.StageFailed || saved.Result.RolledBack {
		t.Fatalf("unrecoverable record was not marked failed: %+v", saved.Result)
	}
	if _, statErr := os.Stat(repo.dir); statErr != nil {
		t.Fatalf("worktree dir missing after failed startup reconcile: %v", statErr)
	}
}
