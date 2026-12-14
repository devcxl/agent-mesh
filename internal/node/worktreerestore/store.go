package worktreerestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/gitops"
)

// ErrNotFound reports that no durable record exists for an idempotency key.
var ErrNotFound = errors.New("worktree restore: record not found")

// Recovery holds everything needed to reconcile an interrupted restore after a
// node restart: the trusted worktree identity, original Git state, target, and
// protected-path manifest (its raw backups live in store artifacts).
type Recovery struct {
	WorktreeDir string                  `json:"worktree_dir"`
	Identity    gitops.WorktreeIdentity `json:"identity"`
	Original    gitops.GitOriginalState `json:"original"`
	Target      gitops.RestoreTarget    `json:"target"`
	Protected   []gitops.ProtectedPath  `json:"protected,omitempty"`
}

// Record pairs the normalized request with its durable result and optional
// crash-recovery state captured before destructive mutation.
type Record struct {
	Request  Request   `json:"request"`
	Result   Result    `json:"result"`
	Recovery *Recovery `json:"recovery,omitempty"`
}

// Store persists restore records as individual JSON files keyed by the
// SHA-256 of the idempotency key. Writes are atomic (temp file + rename) so a
// node crash never leaves a truncated record.
type Store struct {
	mu  sync.Mutex
	dir string
	now func() time.Time
}

// OpenStore creates/loads the restore-state directory. Existing records remain
// readable after a node restart through Get/Find.
func OpenStore(dir string) (*Store, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("worktree restore: state dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("worktree restore: create state dir: %w", err)
	}
	return &Store{dir: dir, now: time.Now}, nil
}

// SetNow overrides the clock in tests.
func (s *Store) SetNow(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

func (s *Store) pathFor(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".json")
}

// Get returns the durable record for key.
func (s *Store) Get(key string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLocked(key)
}

func (s *Store) getLocked(key string) (Record, error) {
	data, err := os.ReadFile(s.pathFor(key))
	if err != nil {
		if os.IsNotExist(err) {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("worktree restore: read record: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return Record{}, fmt.Errorf("worktree restore: decode record: %w", err)
	}
	if rec.Result.IdempotencyKey != key || rec.Request.IdempotencyKey != key {
		return Record{}, fmt.Errorf("worktree restore: record key mismatch for %q", key)
	}
	return rec, nil
}

// Save atomically writes rec.
func (s *Store) Save(rec Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimSpace(rec.Result.IdempotencyKey)
	if key == "" {
		key = strings.TrimSpace(rec.Request.IdempotencyKey)
	}
	if key == "" {
		return errors.New("worktree restore: idempotency key is required")
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("worktree restore: encode record: %w", err)
	}
	dest := s.pathFor(key)
	tmp, err := os.CreateTemp(s.dir, ".restore-*.tmp")
	if err != nil {
		return fmt.Errorf("worktree restore: create temp record: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("worktree restore: write record: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("worktree restore: sync record: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("worktree restore: close record: %w", err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("worktree restore: replace record: %w", err)
	}
	return nil
}

// List returns durable records newest-updated first, capped at limit when
// positive. It is used by diagnostics/status helpers; malformed files are
// skipped rather than poisoning the whole view.
func (s *Store) List(limit int) []Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	var out []Result
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			continue
		}
		var rec Record
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		if rec.Result.IdempotencyKey == "" {
			continue
		}
		out = append(out, rec.Result.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].IdempotencyKey < out[j].IdempotencyKey
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ListRecords returns every decodable durable record. Unlike List, it includes
// recovery state so startup reconciliation can inspect interrupted restores.
func (s *Store) ListRecords() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("worktree restore: list records: %w", err)
	}
	var out []Record
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			continue
		}
		var rec Record
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		if rec.Result.IdempotencyKey == "" || rec.Request.IdempotencyKey == "" {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Result.UpdatedAt.Before(out[j].Result.UpdatedAt)
	})
	return out, nil
}

// artifactPath maps (key, kind) to a private file under the store directory.
func (s *Store) artifactPath(key, kind string) string {
	sum := sha256.Sum256([]byte(key))
	keyHex := hex.EncodeToString(sum[:])
	kind = strings.TrimSpace(kind)
	if kind == "" || strings.ContainsAny(kind, "/\\") || strings.Contains(kind, "..") {
		kind = "artifact"
	}
	return filepath.Join(s.dir, "artifacts", keyHex+"-"+kind)
}

// SaveArtifact atomically persists a private recovery artifact (original Git
// index bytes or a protected tracked file backup).
func (s *Store) SaveArtifact(key, kind string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dest := s.artifactPath(key, kind)
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".artifact-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, dest); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// ReadArtifact loads a previously saved recovery artifact.
func (s *Store) ReadArtifact(key, kind string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.artifactPath(key, kind))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// DeleteArtifact removes one recovery artifact if present.
func (s *Store) DeleteArtifact(key, kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.Remove(s.artifactPath(key, kind))
}

// NewRecord initializes a pending record for req at now.
func NewRecord(req Request, now time.Time) Record {
	return Record{
		Request: req,
		Result: Result{
			IdempotencyKey: req.IdempotencyKey,
			WorktreeID:     req.WorktreeID,
			SessionID:      req.SessionID,
			CheckpointID:   req.CheckpointID,
			Stage:          StagePending,
			StartedAt:      now.UTC(),
			UpdatedAt:      now.UTC(),
			Stages:         []StageEvent{{Stage: StagePending, At: now.UTC()}},
		},
	}
}

// AppendStage moves rec.Result to stage and appends a transition event.
func AppendStage(rec *Record, stage string, now time.Time) {
	if rec == nil {
		return
	}
	rec.Result.Stage = stage
	rec.Result.UpdatedAt = now.UTC()
	rec.Result.Stages = append(rec.Result.Stages, StageEvent{Stage: stage, At: now.UTC()})
}
