//go:build agentmesh_restore_dev

package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// checkSingleRestoreQuarantine is intentionally disabled in the dev-capability
// build: the existing destructive restore service performs startup
// reconciliation after acquiring the session/worktree context.
func checkSingleRestoreQuarantine(*Config) error { return nil }

func prepareSingleRestore(
	ctx context.Context,
	cfg *Config,
	logger *slog.Logger,
	leaseStates *leaseStateTracker,
	gate *worktreeGate,
) (*worktreeRestoreService, error) {
	store, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		return nil, err
	}
	svc := newWorktreeRestoreService(worktreeRestoreConfig{
		Store:            store,
		Resolver:         newLeaseAwareSingleResolver(cfg.WorktreeID, cfg.WorktreeDir, cfg.SessionID, leaseStates),
		Logger:           logger,
		AcquireExclusion: gate.RestoreExclusion(),
	})
	if err := svc.ReconcileInterrupted(ctx); err != nil {
		return nil, fmt.Errorf("reconcile interrupted restores: %w", err)
	}
	return svc, nil
}

func prepareDaemonRestore(
	ctx context.Context,
	cfg *Config,
	logger *slog.Logger,
	registry *daemonWorktreeRegistry,
	leaseStates *leaseStateTracker,
) (*worktreeRestoreService, error) {
	store, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		return nil, err
	}
	svc := newWorktreeRestoreService(worktreeRestoreConfig{
		Store:            store,
		Resolver:         newDaemonLeaseResolver(registry, leaseStates),
		Logger:           logger,
		AcquireExclusion: daemonRestoreExclusion(cfg),
	})
	if err := svc.ReconcileInterrupted(ctx); err != nil {
		logger.Warn("reconcile interrupted restores failed", "err", err)
	}
	return svc, nil
}

func attachRestoreService(service *localService, rs *worktreeRestoreService) {
	if service != nil && rs != nil {
		service.SetRestoreService(rs)
	}
}

func newDaemonRestoreQuarantine(*Config, *daemonStatusStore) func(string) error { return nil }
