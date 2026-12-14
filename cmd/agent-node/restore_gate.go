package main

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// worktreeGate is the in-process shared exclusion between a single/follow
// session's turn execution and a local worktree restore. A restore is rejected
// while a turn is active (including an approval pause); a turn waits for an
// in-flight restore before acquiring the lease/executing tools.
type worktreeGate struct {
	mu          sync.Mutex
	executing   int
	restoring   bool
	restoreDone chan struct{}
}

func newWorktreeGate() *worktreeGate { return &worktreeGate{} }

// BeginExecution reserves an execution slot, waiting while a restore holds the
// gate. The returned release must be called when the turn (including any
// approval pause) finishes.
func (g *worktreeGate) BeginExecution(ctx context.Context) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	for {
		g.mu.Lock()
		if !g.restoring {
			g.executing++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					g.executing--
					g.mu.Unlock()
				})
			}, nil
		}
		wait := g.restoreDone
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// TryBeginRestore acquires the restore exclusion or fails with ErrWorktreeBusy
// when a turn is active.
func (g *worktreeGate) TryBeginRestore() (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	if g.restoring || g.executing > 0 {
		g.mu.Unlock()
		return nil, worktreerestore.ErrWorktreeBusy
	}
	g.restoring = true
	done := make(chan struct{})
	g.restoreDone = done
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.restoring = false
			g.restoreDone = nil
			g.mu.Unlock()
			close(done)
		})
	}, nil
}

// RestoreExclusion adapts the gate to worktreerestore.Config.AcquireExclusion.
func (g *worktreeGate) RestoreExclusion() func(ctx context.Context, worktreeID string) (func() error, error) {
	return func(ctx context.Context, worktreeID string) (func() error, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, err := g.TryBeginRestore()
		if err != nil {
			return nil, err
		}
		return func() error {
			release()
			return nil
		}, nil
	}
}

// daemonRestoreExclusion uses the existing per-worktree local PID/flock lock so
// a daemon restore and a worker run/lease acquisition exclude each other
// across processes as well as within the daemon.
func daemonRestoreExclusion(cfg *Config) func(ctx context.Context, worktreeID string) (func() error, error) {
	return func(ctx context.Context, worktreeID string) (func() error, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cfg == nil {
			return nil, errors.New("agent-node: daemon config is required for restore exclusion")
		}
		lock, err := lease.AcquireLocal(cfg.LocalLockPath(worktreeID))
		if err != nil {
			if errors.Is(err, lease.ErrLocalLockHeld) {
				return nil, fmt.Errorf("%w: %v", worktreerestore.ErrWorktreeBusy, err)
			}
			return nil, err
		}
		return lock.Release, nil
	}
}
