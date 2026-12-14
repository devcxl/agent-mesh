package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// daemonWorktreeRegistry tracks the worktree path learned from discovery and
// the live worker lease fence for each worktree hosted by a resident daemon.
// Paths are persisted under the daemon state dir so a restart can still locate
// a previously hosted worktree; leases are intentionally memory-only because
// no worker owns a lease across process death.
type daemonWorktreeRegistry struct {
	mu       sync.Mutex
	pathFile string
	paths    map[string]string
	leases   map[string]daemonLease
}

type daemonLease struct {
	SessionID string
	Token     int64
}

func newDaemonWorktreeRegistry(stateDir string) (*daemonWorktreeRegistry, error) {
	r := &daemonWorktreeRegistry{
		paths:  map[string]string{},
		leases: map[string]daemonLease{},
	}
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
	var paths map[string]string
	if err := json.Unmarshal(data, &paths); err != nil {
		return
	}
	for id, path := range paths {
		id = strings.TrimSpace(id)
		path = strings.TrimSpace(path)
		if id != "" && path != "" {
			r.paths[id] = path
		}
	}
}

func (r *daemonWorktreeRegistry) persistLocked() error {
	if r.pathFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.pathFile), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r.paths, "", "  ")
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

// RegisterPath records that this daemon hosts worktreeID at path.
func (r *daemonWorktreeRegistry) RegisterPath(worktreeID, path string) error {
	if r == nil {
		return nil
	}
	worktreeID = strings.TrimSpace(worktreeID)
	path = strings.TrimSpace(path)
	if worktreeID == "" || path == "" {
		return errors.New("worktree restore: worktree id and path are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths[worktreeID] == path {
		return nil
	}
	r.paths[worktreeID] = path
	return r.persistLocked()
}

// AcquireLease records the live fencing token for a worker on worktreeID.
func (r *daemonWorktreeRegistry) AcquireLease(worktreeID, sessionID, path string, token int64) error {
	if r == nil {
		return nil
	}
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	path = strings.TrimSpace(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	if worktreeID == "" || sessionID == "" || token <= 0 {
		return errors.New("worktree restore: lease identity and token are required")
	}
	changed := false
	if path != "" && r.paths[worktreeID] != path {
		r.paths[worktreeID] = path
		changed = true
	}
	r.leases[worktreeID] = daemonLease{SessionID: sessionID, Token: token}
	if changed {
		return r.persistLocked()
	}
	return nil
}

// ReleaseLease clears the active lease only when token still matches, so a
// late release from an old worker cannot erase a newer epoch.
func (r *daemonWorktreeRegistry) ReleaseLease(worktreeID string, token int64) {
	if r == nil {
		return
	}
	worktreeID = strings.TrimSpace(worktreeID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if lease, ok := r.leases[worktreeID]; ok && (token == 0 || lease.Token == token) {
		delete(r.leases, worktreeID)
	}
}

func (r *daemonWorktreeRegistry) ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error) {
	if r == nil {
		return "", fmt.Errorf("%w: daemon registry unavailable", worktreerestore.ErrWrongWorktree)
	}
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	r.mu.Lock()
	path, ok := r.paths[worktreeID]
	lease, active := r.leases[worktreeID]
	r.mu.Unlock()
	if !ok || strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("%w: worktree_id=%s", worktreerestore.ErrWrongWorktree, worktreeID)
	}
	if active {
		if lease.SessionID != "" && sessionID != "" && lease.SessionID != sessionID {
			return "", fmt.Errorf("%w: worktree %s is leased by session %s", worktreerestore.ErrWrongWorktree, worktreeID, lease.SessionID)
		}
		if fencingToken == 0 || fencingToken != lease.Token {
			return "", fmt.Errorf("%w: current=%d requested=%d", worktreerestore.ErrStaleFencing, lease.Token, fencingToken)
		}
		return path, nil
	}
	if fencingToken > 0 {
		return "", fmt.Errorf("%w: no active lease for worktree %s (requested=%d)", worktreerestore.ErrFencingExpired, worktreeID, fencingToken)
	}
	return path, nil
}
