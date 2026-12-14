package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// restoreTargetResolver maps a worktree id to the trusted local checkout path
// after validating the live lease fence. Implementations differ between a
// single-session node (configured path + status fencing token) and a resident
// daemon (per-worktree registry updated by active workers).
type restoreTargetResolver interface {
	ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error)
}

type worktreeRestoreConfig struct {
	Store    *worktreerestore.Store
	Resolver restoreTargetResolver
	Logger   *slog.Logger
	Now      func() time.Time
}

type worktreeRestoreService struct {
	store    *worktreerestore.Store
	resolver restoreTargetResolver
	logger   *slog.Logger
	now      func() time.Time

	// mu serializes accepted restores and completion/status writes. The local
	// service is loopback-only and restores are rare, so a single lock keeps
	// idempotency checks and the destructive Git sequence atomic.
	mu sync.Mutex
}

func newWorktreeRestoreService(cfg worktreeRestoreConfig) *worktreeRestoreService {
	s := &worktreeRestoreService{
		store:    cfg.Store,
		resolver: cfg.Resolver,
		logger:   cfg.Logger,
		now:      cfg.Now,
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

func (s *worktreeRestoreService) Recent(limit int) []worktreerestore.Result {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.List(limit)
}

// Restore executes the idempotent node-side worktree restore and returns the
// durable result. Validation/fencing errors use a non-2xx HTTP status and do
// not create a record or touch disk. An already-accepted key returns its
// stored result without running Git again.
func (s *worktreeRestoreService) Restore(ctx context.Context, raw worktreerestore.Request) (worktreerestore.Result, int, *worktreerestore.ErrorBody) {
	req := raw.Normalize()
	if err := req.Validate(); err != nil {
		return worktreerestore.Result{}, http.StatusBadRequest, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeInvalidRequest, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}
	if s.store == nil || s.resolver == nil {
		return worktreerestore.Result{}, http.StatusServiceUnavailable, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: "worktree restore is not configured on this node",
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, err := s.store.Get(req.IdempotencyKey); err == nil {
		if !existing.Request.SameTarget(req) {
			return worktreerestore.Result{}, http.StatusConflict, &worktreerestore.ErrorBody{
				Code:    worktreerestore.CodeIdempotencyConflict,
				Message: "idempotency key was already used for a different restore request",
				Stage:   existing.Result.Stage, Key: req.IdempotencyKey,
			}
		}
		return existing.Result.Clone(), http.StatusOK, nil
	} else if !errors.Is(err, worktreerestore.ErrNotFound) {
		return worktreerestore.Result{}, http.StatusInternalServerError, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}

	dir, err := s.resolver.ResolveRestoreTarget(req.WorktreeID, req.SessionID, req.FencingToken)
	if err != nil {
		status, code := mapResolveError(err)
		return worktreerestore.Result{}, status, &worktreerestore.ErrorBody{
			Code: code, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}
	if err := gitops.ValidateWorktree(ctx, dir); err != nil {
		return worktreerestore.Result{}, http.StatusUnprocessableEntity, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeWrongWorktree, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}

	rec := worktreerestore.NewRecord(req, s.now())
	if err := s.store.Save(rec); err != nil {
		return worktreerestore.Result{}, http.StatusInternalServerError, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}

	saveStage := func(stage string) {
		worktreerestore.AppendStage(&rec, stage, s.now())
		if err := s.store.Save(rec); err != nil {
			s.logger.Warn("persist restore stage failed", "key", req.IdempotencyKey, "stage", stage, "err", err)
		}
	}

	safetyID := restoreSafetyID(req)
	res, restoreErr := gitops.RestoreSnapshot(ctx, dir, gitops.RestoreOptions{
		TargetTreeSHA:      req.TargetTreeSHA,
		TargetBranchName:   req.TargetBranchName,
		TargetHeadDetached: req.TargetHeadDetached,
		TargetHeadSHA:      req.TargetHeadSHA,
		SafetyCheckpointID: safetyID,
		OnStage:            saveStage,
	})
	if res != nil && res.SafetySnapshot != nil {
		rec.Result.SafetySnapshot = &worktreerestore.SafetySnapshot{
			BranchName:   res.SafetySnapshot.BranchName,
			HeadDetached: res.SafetySnapshot.HeadDetached,
			HeadSHA:      res.SafetySnapshot.HeadSHA,
			TreeSHA:      res.SafetySnapshot.TreeSHA,
			StageTreeSHA: res.SafetySnapshot.StageTreeSHA,
			RefName:      res.SafetySnapshot.RefName,
		}
		rec.Result.AbortedMerge = res.AbortedMerge
		rec.Result.AbortedRebase = res.AbortedRebase
		rec.Result.RemovedUntracked = append([]string(nil), res.RemovedUntracked...)
	}
	if restoreErr != nil {
		// A failure after the worktree was mutated must not leave a silently
		// half-restored checkout: roll back to the safety snapshot when we have
		// one, and record the outcome either way.
		rollbackErr := error(nil)
		if res != nil && res.SafetySnapshot != nil && stageAdvancedPastSafety(rec.Result.Stage) {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, rollbackErr = gitops.RestoreSnapshot(rollbackCtx, dir, gitops.RestoreOptions{
				TargetTreeSHA:      res.SafetySnapshot.TreeSHA,
				TargetBranchName:   res.SafetySnapshot.BranchName,
				TargetHeadDetached: res.SafetySnapshot.HeadDetached,
				TargetHeadSHA:      res.SafetySnapshot.HeadSHA,
				SkipSafetySnapshot: true,
			})
			cancel()
			if rollbackErr == nil {
				rec.Result.RolledBack = true
			}
		}
		rec.Result.ErrorCode = worktreerestore.CodeRestoreFailed
		rec.Result.Error = restoreErr.Error()
		if rollbackErr != nil {
			rec.Result.Error = fmt.Sprintf("%v; rollback to safety snapshot failed: %v", restoreErr, rollbackErr)
		}
		rec.Result.HubPending = false
		rec.Result.DiskRestored = false
		worktreerestore.AppendStage(&rec, worktreerestore.StageFailed, s.now())
		if err := s.store.Save(rec); err != nil {
			s.logger.Warn("persist failed restore record failed", "key", req.IdempotencyKey, "err", err)
		}
		s.logger.Warn("worktree restore failed", "key", req.IdempotencyKey, "dir", dir, "rolled_back", rec.Result.RolledBack, "err", restoreErr)
		return worktreerestore.Result{}, http.StatusInternalServerError, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: rec.Result.Error,
			Stage: worktreerestore.StageFailed, Key: req.IdempotencyKey,
		}
	}

	rec.Result.DiskRestored = true
	rec.Result.HubPending = true
	worktreerestore.AppendStage(&rec, worktreerestore.StageAwaitingHub, s.now())
	if err := s.store.Save(rec); err != nil {
		return worktreerestore.Result{}, http.StatusInternalServerError, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}
	s.logger.Info("worktree restored; awaiting Hub branch completion",
		"key", req.IdempotencyKey, "worktree_id", req.WorktreeID, "checkpoint_id", req.CheckpointID)
	return rec.Result.Clone(), http.StatusOK, nil
}

func stageAdvancedPastSafety(stage string) bool {
	switch stage {
	case worktreerestore.StageRestoringGit, worktreerestore.StageSwitchingBranch:
		return true
	default:
		return false
	}
}

func restoreSafetyID(req worktreerestore.Request) string {
	sum := sha256.Sum256([]byte(req.IdempotencyKey + "\x00" + req.CheckpointID))
	return "safety-" + hex.EncodeToString(sum[:12])
}

// Complete marks the Hub conversation branch restoration finished for an
// accepted idempotency key. Repeating it is a no-op returning the same result.
func (s *worktreeRestoreService) Complete(key string) (worktreerestore.Result, int, *worktreerestore.ErrorBody) {
	key = strings.TrimSpace(key)
	if key == "" {
		return worktreerestore.Result{}, http.StatusBadRequest, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeInvalidRequest, Message: "idempotency_key is required",
		}
	}
	if s.store == nil {
		return worktreerestore.Result{}, http.StatusServiceUnavailable, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: "worktree restore is not configured on this node",
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Get(key)
	if err != nil {
		if errors.Is(err, worktreerestore.ErrNotFound) {
			return worktreerestore.Result{}, http.StatusNotFound, &worktreerestore.ErrorBody{
				Code: worktreerestore.CodeNotFound, Message: "restore record not found", Key: key,
			}
		}
		return worktreerestore.Result{}, http.StatusInternalServerError, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: err.Error(), Key: key,
		}
	}
	switch {
	case rec.Result.Stage == worktreerestore.StageDone && rec.Result.HubCompleted:
		return rec.Result.Clone(), http.StatusOK, nil
	case rec.Result.DiskRestored && (rec.Result.Stage == worktreerestore.StageAwaitingHub || rec.Result.HubPending):
		now := s.now().UTC()
		rec.Result.HubPending = false
		rec.Result.HubCompleted = true
		rec.Result.CompletedAt = &now
		worktreerestore.AppendStage(&rec, worktreerestore.StageDone, now)
		if err := s.store.Save(rec); err != nil {
			return worktreerestore.Result{}, http.StatusInternalServerError, &worktreerestore.ErrorBody{
				Code: worktreerestore.CodeRestoreFailed, Message: err.Error(), Key: key,
			}
		}
		return rec.Result.Clone(), http.StatusOK, nil
	default:
		return worktreerestore.Result{}, http.StatusConflict, &worktreerestore.ErrorBody{
			Code:    worktreerestore.CodeRestoreFailed,
			Message: fmt.Sprintf("restore is not awaiting Hub completion (stage=%s)", rec.Result.Stage),
			Stage:   rec.Result.Stage, Key: key,
		}
	}
}

// Status returns the durable record for key, including an awaiting_hub partial
// state after a node restart.
func (s *worktreeRestoreService) Status(key string) (worktreerestore.Result, int, *worktreerestore.ErrorBody) {
	key = strings.TrimSpace(key)
	if key == "" {
		return worktreerestore.Result{}, http.StatusBadRequest, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeInvalidRequest, Message: "idempotency_key is required",
		}
	}
	if s.store == nil {
		return worktreerestore.Result{}, http.StatusServiceUnavailable, &worktreerestore.ErrorBody{
			Code: worktreerestore.CodeRestoreFailed, Message: "worktree restore is not configured on this node",
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Get(key)
	if err != nil {
		status := http.StatusInternalServerError
		code := worktreerestore.CodeRestoreFailed
		if errors.Is(err, worktreerestore.ErrNotFound) {
			status = http.StatusNotFound
			code = worktreerestore.CodeNotFound
		}
		return worktreerestore.Result{}, status, &worktreerestore.ErrorBody{Code: code, Message: err.Error(), Key: key}
	}
	return rec.Result.Clone(), http.StatusOK, nil
}

func mapResolveError(err error) (int, string) {
	switch {
	case errors.Is(err, worktreerestore.ErrStaleFencing):
		return http.StatusConflict, worktreerestore.CodeStaleFencing
	case errors.Is(err, worktreerestore.ErrFencingExpired):
		return http.StatusConflict, worktreerestore.CodeFencingExpired
	case errors.Is(err, worktreerestore.ErrWrongWorktree):
		return http.StatusNotFound, worktreerestore.CodeWrongWorktree
	default:
		return http.StatusConflict, worktreerestore.CodeRestoreFailed
	}
}

// ---- single-session / follow resolver -------------------------------------

type singleWorktreeResolver struct {
	worktreeID  string
	worktreeDir string
	store       *statusStore
}

func newSingleWorktreeResolver(worktreeID, worktreeDir string, store *statusStore) *singleWorktreeResolver {
	return &singleWorktreeResolver{worktreeID: strings.TrimSpace(worktreeID), worktreeDir: worktreeDir, store: store}
}

func (r *singleWorktreeResolver) ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error) {
	worktreeID = strings.TrimSpace(worktreeID)
	sessionID = strings.TrimSpace(sessionID)
	if r == nil || worktreeID == "" || worktreeID != r.worktreeID {
		return "", fmt.Errorf("%w: requested=%s hosted=%s", worktreerestore.ErrWrongWorktree, worktreeID, r.worktreeID)
	}
	current := int64(0)
	if r.store != nil {
		snap := r.store.Snapshot()
		if snap.WorktreeID != "" && worktreeID != snap.WorktreeID {
			return "", fmt.Errorf("%w: requested=%s hosted=%s", worktreerestore.ErrWrongWorktree, worktreeID, snap.WorktreeID)
		}
		hostedSession := strings.TrimSpace(snap.SessionID)
		if hostedSession == "" {
			hostedSession = strings.TrimSpace(snap.LeaseSessionID)
		}
		if hostedSession != "" && sessionID != hostedSession {
			return "", fmt.Errorf("%w: requested session %s does not match hosted session %s",
				worktreerestore.ErrWrongWorktree, sessionID, hostedSession)
		}
		current = snap.FencingToken
	}
	if current > 0 {
		if fencingToken != current {
			return "", fmt.Errorf("%w: current=%d requested=%d", worktreerestore.ErrStaleFencing, current, fencingToken)
		}
	} else if fencingToken > 0 {
		return "", fmt.Errorf("%w: no active lease (requested=%d)", worktreerestore.ErrFencingExpired, fencingToken)
	}
	return r.worktreeDir, nil
}

// ---- local service HTTP handlers ------------------------------------------

func (s *localService) handleWorktreeRestore(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeRestoreError(w, http.StatusUnauthorized, worktreerestore.ErrorBody{Code: worktreerestore.CodeInvalidRequest, Message: "unauthorized"})
		return
	}
	if s.restores == nil {
		writeRestoreError(w, http.StatusServiceUnavailable, worktreerestore.ErrorBody{Code: worktreerestore.CodeRestoreFailed, Message: "worktree restore is not configured on this node"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		key := strings.TrimSpace(r.URL.Query().Get("idempotency_key"))
		if key == "" {
			key = strings.TrimSpace(r.URL.Query().Get("key"))
		}
		res, status, errBody := s.restores.Status(key)
		if errBody != nil {
			writeRestoreError(w, status, *errBody)
			return
		}
		writeJSON(w, http.StatusOK, res)
	case http.MethodPost:
		var req worktreerestore.Request
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeRestoreError(w, http.StatusBadRequest, worktreerestore.ErrorBody{
				Code: worktreerestore.CodeInvalidRequest, Message: "decode request: " + err.Error(),
			})
			return
		}
		ctx := r.Context()
		res, status, errBody := s.restores.Restore(ctx, req)
		if errBody != nil {
			writeRestoreError(w, status, *errBody)
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeRestoreError(w, http.StatusMethodNotAllowed, worktreerestore.ErrorBody{
			Code: worktreerestore.CodeInvalidRequest, Message: "method not allowed",
		})
	}
}

func (s *localService) handleWorktreeRestoreComplete(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeRestoreError(w, http.StatusUnauthorized, worktreerestore.ErrorBody{Code: worktreerestore.CodeInvalidRequest, Message: "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeRestoreError(w, http.StatusMethodNotAllowed, worktreerestore.ErrorBody{Code: worktreerestore.CodeInvalidRequest, Message: "method not allowed"})
		return
	}
	if s.restores == nil {
		writeRestoreError(w, http.StatusServiceUnavailable, worktreerestore.ErrorBody{Code: worktreerestore.CodeRestoreFailed, Message: "worktree restore is not configured on this node"})
		return
	}
	var body struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeRestoreError(w, http.StatusBadRequest, worktreerestore.ErrorBody{Code: worktreerestore.CodeInvalidRequest, Message: "decode request: " + err.Error()})
		return
	}
	res, status, errBody := s.restores.Complete(body.IdempotencyKey)
	if errBody != nil {
		writeRestoreError(w, status, *errBody)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func writeRestoreError(w http.ResponseWriter, status int, body worktreerestore.ErrorBody) {
	writeJSON(w, status, body)
}
