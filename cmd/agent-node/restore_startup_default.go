//go:build !agentmesh_restore_dev

package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// checkSingleRestoreQuarantine fails closed before a single/follow node
// acquires a lease or executes a turn when durable restore-state contains an
// unresolved restoration for this worktree or corrupt/unreadable records.
func checkSingleRestoreQuarantine(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	return worktreerestore.InspectState(filepath.Join(cfg.StateDir, "restore-state")).CheckWorktree(cfg.WorktreeID)
}

// prepareSingleRestore is a production no-op: default builds never open a
// restore service or automatically run destructive startup reconciliation.
func prepareSingleRestore(context.Context, *Config, *slog.Logger, *leaseStateTracker, *worktreeGate) (*worktreeRestoreService, error) {
	return nil, nil
}

// prepareDaemonRestore is a production no-op: default builds never compile or
// wire the destructive restore service or its startup reconciliation.
func prepareDaemonRestore(context.Context, *Config, *slog.Logger, *daemonWorktreeRegistry, *leaseStateTracker) (*worktreeRestoreService, error) {
	return nil, nil
}

// attachRestoreService is a production no-op; the local service only exposes
// /healthz and /v1/status.
func attachRestoreService(*localService, *worktreeRestoreService) {}

// newDaemonRestoreQuarantine inspects restore-state at startup so an
// unresolved/corrupt record is surfaced on /v1/status, and re-checks each work
// item before the daemon may claim or execute it.
func newDaemonRestoreQuarantine(cfg *Config, status *daemonStatusStore) func(string) error {
	if cfg == nil {
		return nil
	}
	stateDir := filepath.Join(cfg.StateDir, "restore-state")
	if inspection := worktreerestore.InspectState(stateDir); inspection.HasBlocking() {
		if status != nil {
			status.SetError(errors.New(inspection.ActionableSummary()))
		}
	}
	return func(worktreeID string) error {
		return worktreerestore.InspectState(stateDir).CheckWorktree(worktreeID)
	}
}
