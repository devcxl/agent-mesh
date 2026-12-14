package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// leaseStateTracker is the shared restore-authorization snapshot populated by
// lease.Guard lifecycle callbacks. It is updated on Acquire/Release/Reset/loss
// and renewed expiry, so a token recorded before an approval pause is never
// mistaken for the live token after re-acquisition.
type leaseStateTracker struct {
	mu        sync.RWMutex
	snapshots map[string]lease.Snapshot
}

func newLeaseStateTracker() *leaseStateTracker {
	return &leaseStateTracker{snapshots: make(map[string]lease.Snapshot)}
}

// Update stores the latest synchronized guard snapshot for its worktree.
func (t *leaseStateTracker) Update(snapshot lease.Snapshot) {
	if t == nil || strings.TrimSpace(snapshot.WorktreeID) == "" {
		return
	}
	t.mu.Lock()
	t.snapshots[strings.TrimSpace(snapshot.WorktreeID)] = snapshot
	t.mu.Unlock()
}

// Snapshot returns the latest snapshot for worktreeID.
func (t *leaseStateTracker) Snapshot(worktreeID string) (lease.Snapshot, bool) {
	if t == nil {
		return lease.Snapshot{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	snap, ok := t.snapshots[strings.TrimSpace(worktreeID)]
	return snap, ok
}

// authorizeLeaseSnapshot validates session identity, held state, live epoch,
// and expiry for a restore request against one guard snapshot.
func authorizeLeaseSnapshot(snapshot lease.Snapshot, requestedSessionID string, requestedToken int64, now time.Time) error {
	if requestedSessionID == "" {
		return fmt.Errorf("%w: session_id is required", worktreerestore.ErrWrongWorktree)
	}
	if snapshot.SessionID != "" && snapshot.SessionID != requestedSessionID {
		return fmt.Errorf("%w: worktree %s is leased by session %s", worktreerestore.ErrWrongWorktree, snapshot.WorktreeID, snapshot.SessionID)
	}
	if snapshot.Held {
		if snapshot.LeaseExpiresAt.IsZero() || !now.Before(snapshot.LeaseExpiresAt) {
			return fmt.Errorf("%w: live lease expired at %s", worktreerestore.ErrFencingExpired, snapshot.LeaseExpiresAt.UTC().Format(time.RFC3339))
		}
		if requestedToken <= 0 || requestedToken != snapshot.FencingToken {
			return fmt.Errorf("%w: current=%d requested=%d", worktreerestore.ErrStaleFencing, snapshot.FencingToken, requestedToken)
		}
		return nil
	}
	if requestedToken > 0 {
		return fmt.Errorf("%w: no active lease for worktree %s (requested=%d)", worktreerestore.ErrFencingExpired, snapshot.WorktreeID, requestedToken)
	}
	return nil
}

// leaseAwareSingleResolver authorizes single/follow restore requests from the
// configured session identity and the live lease.Guard snapshot. It replaces
// the old status-store-only check, which ignored session_id and lagged behind
// release/reacquire during approval pauses.
type leaseAwareSingleResolver struct {
	worktreeID  string
	worktreeDir string
	sessionID   string
	states      *leaseStateTracker
	now         func() time.Time
}

func newLeaseAwareSingleResolver(worktreeID, worktreeDir, sessionID string, states *leaseStateTracker) *leaseAwareSingleResolver {
	return &leaseAwareSingleResolver{
		worktreeID:  strings.TrimSpace(worktreeID),
		worktreeDir: worktreeDir,
		sessionID:   strings.TrimSpace(sessionID),
		states:      states,
		now:         time.Now,
	}
}

func (r *leaseAwareSingleResolver) ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error) {
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	if r == nil || worktreeID == "" || worktreeID != r.worktreeID {
		hosted := ""
		if r != nil {
			hosted = r.worktreeID
		}
		return "", fmt.Errorf("%w: requested=%s hosted=%s", worktreerestore.ErrWrongWorktree, worktreeID, hosted)
	}
	if sessionID != r.sessionID {
		return "", fmt.Errorf("%w: requested session %s does not match hosted session %s",
			worktreerestore.ErrWrongWorktree, sessionID, r.sessionID)
	}
	snapshot, ok := r.states.Snapshot(worktreeID)
	if !ok {
		if fencingToken > 0 {
			return "", fmt.Errorf("%w: no active lease for worktree %s (requested=%d)", worktreerestore.ErrFencingExpired, worktreeID, fencingToken)
		}
		if sessionID != r.sessionID {
			return "", fmt.Errorf("%w: wrong session", worktreerestore.ErrWrongWorktree)
		}
		return r.worktreeDir, nil
	}
	if err := authorizeLeaseSnapshot(snapshot, sessionID, fencingToken, r.now().UTC()); err != nil {
		return "", err
	}
	return r.worktreeDir, nil
}

// daemonLeaseResolver combines persisted worktree paths with the live guard
// snapshot tracker for resident-daemon restores.
type daemonLeaseResolver struct {
	registry *daemonWorktreeRegistry
	states   *leaseStateTracker
	now      func() time.Time
}

func newDaemonLeaseResolver(registry *daemonWorktreeRegistry, states *leaseStateTracker) *daemonLeaseResolver {
	return &daemonLeaseResolver{registry: registry, states: states, now: time.Now}
}

// lookupPath exposes only the persisted worktree path, without the old
// token-caching lease authorization.
func (r *daemonWorktreeRegistry) lookupPath(worktreeID string) (string, bool) {
	if r == nil {
		return "", false
	}
	worktreeID = strings.TrimSpace(worktreeID)
	r.mu.Lock()
	defer r.mu.Unlock()
	path, ok := r.paths[worktreeID]
	if !ok || strings.TrimSpace(path) == "" {
		return "", false
	}
	return path, true
}

func (r *daemonLeaseResolver) ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error) {
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	if r == nil || r.registry == nil {
		return "", fmt.Errorf("%w: daemon registry unavailable", worktreerestore.ErrWrongWorktree)
	}
	path, ok := r.registry.lookupPath(worktreeID)
	if !ok {
		return "", fmt.Errorf("%w: worktree_id=%s", worktreerestore.ErrWrongWorktree, worktreeID)
	}
	snapshot, hasSnapshot := r.states.Snapshot(worktreeID)
	if !hasSnapshot {
		if fencingToken > 0 {
			return "", fmt.Errorf("%w: no active lease for worktree %s (requested=%d)", worktreerestore.ErrFencingExpired, worktreeID, fencingToken)
		}
		return path, nil
	}
	if err := authorizeLeaseSnapshot(snapshot, sessionID, fencingToken, r.now().UTC()); err != nil {
		return "", err
	}
	if snapshot.WorktreeID != "" && snapshot.WorktreeID != worktreeID {
		return "", fmt.Errorf("%w: requested=%s hosted=%s", worktreerestore.ErrWrongWorktree, worktreeID, snapshot.WorktreeID)
	}
	return path, nil
}
