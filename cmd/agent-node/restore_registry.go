package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// daemonWorktreeRegistry stores trusted worktree roots for the resident daemon.
// A path is registered only after a successful ownership claim/lease and is
// persisted with its canonical root + git-dir identity so restarts and restores
// reject replacement repositories, moved roots and symlink swaps. Live lease
// authorization comes from the shared leaseStateTracker (lease.Guard
// OnLeaseChange snapshots), not from state cached here.
type daemonWorktreeRegistry struct {
	mu       sync.Mutex
	pathFile string
	entries  map[string]daemonWorktreeEntry
}

type daemonWorktreeEntry struct {
	Path      string                  `json:"path"`
	SessionID string                  `json:"session_id,omitempty"`
	Identity  gitops.WorktreeIdentity `json:"identity"`
}

func newDaemonWorktreeRegistry(stateDir string) (*daemonWorktreeRegistry, error) {
	r := &daemonWorktreeRegistry{entries: map[string]daemonWorktreeEntry{}}
	stateDir = strings.TrimSpace(stateDir)
	if stateDir != "" {
		r.pathFile = filepath.Join(stateDir, "worktree-paths.json")
		r.load()
	}
	return r, nil
}

func (r *daemonWorktreeRegistry) load() {
	if r == nil || r.pathFile == "" {
		return
	}
	data, err := os.ReadFile(r.pathFile)
	if err != nil {
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return
	}
	for id, value := range raw {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var entry daemonWorktreeEntry
		if err := json.Unmarshal(value, &entry); err != nil {
			// Legacy path-only entries have no verified identity and are not
			// trusted; a new successful lease claim re-registers them.
			continue
		}
		entry.Path = strings.TrimSpace(entry.Path)
		if entry.Path == "" || entry.Identity.Root == "" || entry.Identity.GitDir == "" {
			continue
		}
		r.entries[id] = entry
	}
}

func (r *daemonWorktreeRegistry) persistLocked() error {
	if r.pathFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.pathFile), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r.entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.pathFile), ".worktrees-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, r.pathFile); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// RegisterPath is intentionally disabled: discovery alone must never persist a
// path. Paths become trusted only through AcquireLease after a successful
// ownership claim.
func (r *daemonWorktreeRegistry) RegisterPath(worktreeID, path string) error {
	return errors.New("worktree restore: paths are registered only after a successful ownership claim/lease")
}

// AcquireLease validates and persists the trusted worktree root/identity after
// a worker successfully claimed work and acquired its fencing lease. Repeated
// calls for an already trusted worktree only update the bound session.
func (r *daemonWorktreeRegistry) AcquireLease(ctx context.Context, worktreeID, sessionID, path string, token int64, expiresAt time.Time) error {
	if r == nil {
		return nil
	}
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	path = strings.TrimSpace(path)
	if worktreeID == "" || sessionID == "" || token <= 0 {
		return errors.New("worktree restore: lease identity and token are required")
	}
	if path == "" {
		return errors.New("worktree restore: trusted worktree path is required")
	}
	r.mu.Lock()
	entry, exists := r.entries[worktreeID]
	r.mu.Unlock()
	if exists && (entry.Path == path || entry.Identity.Root == path) {
		if entry.SessionID == sessionID {
			return nil
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		entry = r.entries[worktreeID]
		if entry.SessionID != sessionID {
			entry.SessionID = sessionID
			r.entries[worktreeID] = entry
			return r.persistLocked()
		}
		return nil
	}
	identity, err := gitops.InspectWorktree(ctx, path)
	if err != nil {
		return fmt.Errorf("worktree restore: inspect worktree %q: %w", path, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, exists = r.entries[worktreeID]
	if !exists {
		r.entries[worktreeID] = daemonWorktreeEntry{Path: identity.Root, SessionID: sessionID, Identity: identity}
		return r.persistLocked()
	}
	if entry.Path != identity.Root && entry.Path != path {
		return fmt.Errorf("worktree restore: worktree %s path changed from %q to %q; refusing to trust replacement", worktreeID, entry.Path, identity.Root)
	}
	if !entry.Identity.Same(identity) {
		return fmt.Errorf("%w: worktree %s was replaced at %q", gitops.ErrWorktreeIdentityMismatch, worktreeID, path)
	}
	if entry.SessionID != sessionID {
		entry.SessionID = sessionID
		r.entries[worktreeID] = entry
		return r.persistLocked()
	}
	return nil
}

// trustedPath returns the persisted checkout root only after re-validating
// session binding and canonical worktree/git-dir identity.
func (r *daemonWorktreeRegistry) trustedPath(ctx context.Context, worktreeID, sessionID string) (string, error) {
	if r == nil {
		return "", fmt.Errorf("%w: daemon registry unavailable", worktreerestore.ErrWrongWorktree)
	}
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	r.mu.Lock()
	entry, ok := r.entries[worktreeID]
	r.mu.Unlock()
	if !ok || strings.TrimSpace(entry.Path) == "" || entry.Identity.Root == "" {
		return "", fmt.Errorf("%w: worktree_id=%s", worktreerestore.ErrWrongWorktree, worktreeID)
	}
	if sessionID == "" || (entry.SessionID != "" && entry.SessionID != sessionID) {
		return "", fmt.Errorf("%w: worktree %s is bound to a different session", worktreerestore.ErrWrongWorktree, worktreeID)
	}
	if err := gitops.CheckWorktreeIdentity(ctx, entry.Path, entry.Identity); err != nil {
		return "", fmt.Errorf("%w: %v", worktreerestore.ErrWrongWorktree, err)
	}
	return entry.Path, nil
}
