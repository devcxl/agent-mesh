//go:build agentmesh_restore_dev

package worktreerestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/gitops"
)

// Resolver validates that this node hosts worktreeID, that sessionID owns or
// last owned it, and that the live lease fence matches fencingToken. It returns
// the trusted local checkout root.
type Resolver interface {
	ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error)
}

// ResolverFunc adapts a function to Resolver.
type ResolverFunc func(worktreeID, sessionID string, fencingToken int64) (string, error)

func (f ResolverFunc) ResolveRestoreTarget(worktreeID, sessionID string, fencingToken int64) (string, error) {
	return f(worktreeID, sessionID, fencingToken)
}

// Config configures the node-local restore service.
type Config struct {
	Store    *Store
	Resolver Resolver
	Logger   *slog.Logger
	Now      func() time.Time
	// AcquireExclusion takes the shared per-worktree execution/restore
	// exclusion for the duration of validation + Git mutation. It must fail
	// with ErrWorktreeBusy (or a wrapped error) when an execution is active.
	AcquireExclusion func(ctx context.Context, worktreeID string) (func() error, error)
	// Fault is a test seam invoked after named apply stages.
	Fault func(key, step string) error
	// PersistHook is a test seam invoked before persisting a restore stage.
	PersistHook func(key, stage string) error
}

// Service is the durable worktree restore state machine shared by agent-node's
// local HTTP service and integration tests.
type Service struct {
	store            *Store
	resolver         Resolver
	logger           *slog.Logger
	now              func() time.Time
	acquireExclusion func(ctx context.Context, worktreeID string) (func() error, error)
	fault            func(key, step string) error
	persistHook      func(key, stage string) error

	mu      sync.Mutex
	blocked map[string]string
}

// NewService builds a restore service.
func NewService(cfg Config) *Service {
	s := &Service{
		store:            cfg.Store,
		resolver:         cfg.Resolver,
		logger:           cfg.Logger,
		now:              cfg.Now,
		acquireExclusion: cfg.AcquireExclusion,
		fault:            cfg.Fault,
		persistHook:      cfg.PersistHook,
		blocked:          map[string]string{},
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// Recent returns the most recent durable restore results.
func (s *Service) Recent(limit int) []Result {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.List(limit)
}

func (s *Service) saveRecord(rec Record, stage string) error {
	if s.persistHook != nil {
		if err := s.persistHook(rec.Request.IdempotencyKey, stage); err != nil {
			return err
		}
	}
	return s.store.Save(rec)
}

func (s *Service) withExclusion(ctx context.Context, worktreeID string) (func(), error) {
	if s.acquireExclusion == nil {
		return func() {}, nil
	}
	release, err := s.acquireExclusion(ctx, strings.TrimSpace(worktreeID))
	if err != nil {
		if errors.Is(err, ErrWorktreeBusy) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrWorktreeBusy, err)
	}
	return func() {
		if release != nil {
			if err := release(); err != nil {
				s.logger.Warn("release restore exclusion failed", "worktree_id", worktreeID, "err", err)
			}
		}
	}, nil
}

// Restore executes the idempotent node-side worktree restore and returns the
// durable result. Validation/fencing errors use a non-2xx HTTP status and do
// not create a record or touch disk.
func (s *Service) Restore(ctx context.Context, raw Request) (Result, int, *ErrorBody) {
	req := raw.Normalize()
	if err := req.Validate(); err != nil {
		return Result{}, http.StatusBadRequest, &ErrorBody{
			Code: CodeInvalidRequest, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}
	if s.store == nil || s.resolver == nil {
		return Result{}, http.StatusServiceUnavailable, &ErrorBody{
			Code: CodeRestoreFailed, Message: "worktree restore is not configured on this node",
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if msg := s.blocked[req.WorktreeID]; msg != "" {
		return Result{}, http.StatusConflict, &ErrorBody{
			Code: CodeRecoveryRequired, Message: msg, Key: req.IdempotencyKey,
		}
	}

	existing, err := s.store.Get(req.IdempotencyKey)
	if err == nil {
		if !existing.Request.SameTarget(req) {
			return Result{}, http.StatusConflict, &ErrorBody{
				Code:    CodeIdempotencyConflict,
				Message: "idempotency key was already used for a different restore request",
				Stage:   existing.Result.Stage, Key: req.IdempotencyKey,
			}
		}
		if isInterruptedRecord(existing) {
			if err := s.reconcileRecordLocked(ctx, &existing); err != nil {
				return Result{}, http.StatusConflict, &ErrorBody{
					Code: CodeRecoveryRequired, Message: err.Error(), Stage: existing.Result.Stage, Key: req.IdempotencyKey,
				}
			}
			if err := s.store.Save(existing); err != nil {
				return Result{}, http.StatusInternalServerError, &ErrorBody{
					Code: CodeRestoreFailed, Message: "persist reconciled restore record: " + err.Error(), Key: req.IdempotencyKey,
				}
			}
			if existing.Result.RolledBack {
				// The interrupted attempt is fully undone; allow the same key
				// and target to retry from a clean state.
				s.deleteRecordArtifacts(req.IdempotencyKey, existing)
				existing = Record{}
				err = ErrNotFound
			}
		}
		if err == nil {
			switch existing.Result.Stage {
			case StageAwaitingHub, StageDone:
				if verr, status, body := s.verifyStoredCheckout(ctx, req, existing); verr != nil {
					return Result{}, status, body
				}
				return existing.Result.Clone(), http.StatusOK, nil
			case StageFailed:
				if existing.Result.RolledBack && existing.Recovery == nil {
					s.deleteRecordArtifacts(req.IdempotencyKey, existing)
					existing = Record{}
					err = ErrNotFound
				} else if existing.Recovery != nil || !existing.Result.RolledBack {
					return Result{}, http.StatusConflict, &ErrorBody{
						Code: CodeRecoveryRequired, Stage: existing.Result.Stage, Key: req.IdempotencyKey,
						Message: "previous restore failed without a verified rollback; refusing to reuse the key",
					}
				}
			default:
				return Result{}, http.StatusConflict, &ErrorBody{
					Code: CodeRecoveryRequired, Stage: existing.Result.Stage, Key: req.IdempotencyKey,
					Message: fmt.Sprintf("restore record is in an unrecognized stage %q", existing.Result.Stage),
				}
			}
		}
	} else if !errors.Is(err, ErrNotFound) {
		return Result{}, http.StatusInternalServerError, &ErrorBody{
			Code: CodeRestoreFailed, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}

	release, err := s.withExclusion(ctx, req.WorktreeID)
	if err != nil {
		return Result{}, http.StatusConflict, &ErrorBody{
			Code: CodeWorktreeBusy, Message: err.Error(), Key: req.IdempotencyKey,
		}
	}
	defer release()

	dir, err := s.resolver.ResolveRestoreTarget(req.WorktreeID, req.SessionID, req.FencingToken)
	if err != nil {
		status, code := MapResolveError(err)
		return Result{}, status, &ErrorBody{Code: code, Message: err.Error(), Key: req.IdempotencyKey}
	}
	safetyID := restoreSafetyID(req)
	plan, err := gitops.PrepareRestore(ctx, dir, gitops.RestoreOptions{
		TargetTreeSHA:      req.TargetTreeSHA,
		TargetBranchName:   req.TargetBranchName,
		TargetHeadDetached: req.TargetHeadDetached,
		TargetHeadSHA:      req.TargetHeadSHA,
		SafetyCheckpointID: safetyID,
	})
	if err != nil {
		status, code := mapPrepareError(err)
		return Result{}, status, &ErrorBody{Code: code, Message: err.Error(), Key: req.IdempotencyKey}
	}

	if err := s.savePlanArtifacts(req.IdempotencyKey, plan); err != nil {
		s.deletePlanArtifacts(req.IdempotencyKey, plan)
		return Result{}, http.StatusInternalServerError, &ErrorBody{
			Code: CodeRestoreFailed, Message: "persist restore backups: " + err.Error(), Key: req.IdempotencyKey,
		}
	}

	rec := NewRecord(req, s.now())
	if plan.Safety != nil {
		rec.Result.SafetySnapshot = &SafetySnapshot{
			BranchName:   plan.Safety.BranchName,
			HeadDetached: plan.Safety.HeadDetached,
			HeadSHA:      plan.Safety.HeadSHA,
			TreeSHA:      plan.Safety.TreeSHA,
			StageTreeSHA: plan.Safety.StageTreeSHA,
			RefName:      plan.Safety.RefName,
		}
	}
	rec.Recovery = &Recovery{
		WorktreeDir: dir,
		Identity:    plan.Identity,
		Original:    plan.Original,
		Target:      plan.Target,
		Protected:   append([]gitops.ProtectedPath(nil), plan.Protected...),
	}
	AppendStage(&rec, StageSafetySnapshot, s.now())
	if err := s.saveRecord(rec, StageSafetySnapshot); err != nil {
		s.deletePlanArtifacts(req.IdempotencyKey, plan)
		return Result{}, http.StatusInternalServerError, &ErrorBody{
			Code: CodeRestoreFailed, Message: "persist restore record: " + err.Error(), Key: req.IdempotencyKey,
		}
	}

	hooks := gitops.RestoreHooks{
		BeforeStage: func(stage string) error {
			AppendStage(&rec, stage, s.now())
			if err := s.saveRecord(rec, stage); err != nil {
				return fmt.Errorf("persist restore stage %s: %w", stage, err)
			}
			return nil
		},
		Fault: func(step string) error {
			if s.fault == nil {
				return nil
			}
			return s.fault(req.IdempotencyKey, step)
		},
	}
	res, applyErr := plan.Apply(ctx, hooks)
	if res != nil {
		rec.Result.AbortedMerge = res.AbortedMerge
		rec.Result.AbortedRebase = res.AbortedRebase
		rec.Result.RemovedUntracked = append([]string(nil), res.RemovedUntracked...)
	}
	if applyErr == nil {
		if err := gitops.VerifyCheckoutState(ctx, dir, plan.Target); err != nil {
			applyErr = fmt.Errorf("verify restored checkout: %w", err)
		}
	}
	if applyErr != nil {
		return s.failRestoreLocked(ctx, &rec, plan, applyErr)
	}

	rec.Result.DiskRestored = true
	rec.Result.HubPending = true
	AppendStage(&rec, StageAwaitingHub, s.now())
	if err := s.saveRecord(rec, StageAwaitingHub); err != nil {
		return s.failRestoreLocked(ctx, &rec, plan, fmt.Errorf("persist awaiting_hub record: %w", err))
	}
	s.deletePlanArtifacts(req.IdempotencyKey, plan)
	s.logger.Info("worktree restored; awaiting Hub branch completion",
		"key", req.IdempotencyKey, "worktree_id", req.WorktreeID, "checkpoint_id", req.CheckpointID)
	return rec.Result.Clone(), http.StatusOK, nil
}

func (s *Service) failRestoreLocked(ctx context.Context, rec *Record, plan *gitops.RestorePlan, cause error) (Result, int, *ErrorBody) {
	rollbackCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	rollbackErr := s.rollbackRecordLocked(rollbackCtx, rec)
	cancel()
	if rollbackErr == nil {
		rec.Result.RolledBack = true
		rec.Result.Error = fmt.Sprintf("%v (rolled back to pre-restore state)", cause)
		rec.Recovery = nil
		s.deletePlanArtifacts(rec.Request.IdempotencyKey, plan)
	} else {
		rec.Result.RolledBack = false
		rec.Result.Error = fmt.Sprintf("%v; rollback to safety snapshot failed: %v", cause, rollbackErr)
		s.blocked[rec.Request.WorktreeID] = rec.Result.Error
	}
	rec.Result.ErrorCode = CodeRestoreFailed
	rec.Result.HubPending = false
	rec.Result.DiskRestored = false
	AppendStage(rec, StageFailed, s.now())
	if err := s.store.Save(*rec); err != nil {
		s.logger.Warn("persist failed restore record failed", "key", rec.Request.IdempotencyKey, "err", err)
	}
	s.logger.Warn("worktree restore failed", "key", rec.Request.IdempotencyKey,
		"worktree_id", rec.Request.WorktreeID, "rolled_back", rec.Result.RolledBack, "err", cause)
	return Result{}, http.StatusInternalServerError, &ErrorBody{
		Code: CodeRestoreFailed, Message: rec.Result.Error,
		Stage: StageFailed, Key: rec.Request.IdempotencyKey,
	}
}

func (s *Service) verifyStoredCheckout(ctx context.Context, req Request, rec Record) (error, int, *ErrorBody) {
	release, err := s.withExclusion(ctx, req.WorktreeID)
	if err != nil {
		return err, http.StatusConflict, &ErrorBody{Code: CodeWorktreeBusy, Message: err.Error(), Key: req.IdempotencyKey}
	}
	defer release()
	if _, err := s.resolver.ResolveRestoreTarget(req.WorktreeID, req.SessionID, req.FencingToken); err != nil {
		status, code := MapResolveError(err)
		return err, status, &ErrorBody{Code: code, Message: err.Error(), Key: req.IdempotencyKey}
	}
	if rec.Recovery == nil {
		err := fmt.Errorf("%w: stored restore has no checkout identity", ErrStateDiverged)
		return err, http.StatusConflict, &ErrorBody{Code: CodeStateDiverged, Message: err.Error(), Stage: rec.Result.Stage, Key: req.IdempotencyKey}
	}
	if err := gitops.CheckWorktreeIdentity(ctx, rec.Recovery.WorktreeDir, rec.Recovery.Identity); err != nil {
		err = fmt.Errorf("%w: %v", ErrStateDiverged, err)
		return err, http.StatusConflict, &ErrorBody{Code: CodeStateDiverged, Message: err.Error(), Stage: rec.Result.Stage, Key: req.IdempotencyKey}
	}
	if err := gitops.VerifyCheckoutState(ctx, rec.Recovery.WorktreeDir, rec.Recovery.Target); err != nil {
		err = fmt.Errorf("%w: %v", ErrStateDiverged, err)
		return err, http.StatusConflict, &ErrorBody{Code: CodeStateDiverged, Message: err.Error(), Stage: rec.Result.Stage, Key: req.IdempotencyKey}
	}
	return nil, 0, nil
}

func (s *Service) rollbackRecordLocked(ctx context.Context, rec *Record) error {
	if rec == nil || rec.Recovery == nil {
		return errors.New("restore record has no recovery state")
	}
	if rec.Result.SafetySnapshot == nil || strings.TrimSpace(rec.Result.SafetySnapshot.TreeSHA) == "" {
		return errors.New("restore record has no safety snapshot tree")
	}
	var indexData []byte
	if rec.Recovery.Original.IndexExists {
		data, err := s.store.ReadArtifact(rec.Request.IdempotencyKey, "index")
		if err != nil {
			return fmt.Errorf("read original index backup: %w", err)
		}
		indexData = data
	}
	var backups []gitops.ProtectedFileBackup
	for _, p := range rec.Recovery.Protected {
		if !p.Tracked || p.SHA256 == "" {
			continue
		}
		data, err := s.store.ReadArtifact(rec.Request.IdempotencyKey, protectedArtifactKind(p.Path))
		if err != nil {
			return fmt.Errorf("read protected backup %q: %w", p.Path, err)
		}
		backups = append(backups, gitops.ProtectedFileBackup{Path: p.Path, Mode: fileMode(p.Mode), Data: data})
	}
	return gitops.RollbackRestore(ctx, gitops.RollbackInput{
		RepoDir:          rec.Recovery.WorktreeDir,
		Identity:         rec.Recovery.Identity,
		Original:         rec.Recovery.Original,
		SafetyTreeSHA:    rec.Result.SafetySnapshot.TreeSHA,
		IndexData:        indexData,
		Protected:        rec.Recovery.Protected,
		ProtectedBackups: backups,
	})
}

func (s *Service) reconcileRecordLocked(ctx context.Context, rec *Record) error {
	release, err := s.withExclusion(ctx, rec.Request.WorktreeID)
	if err != nil {
		return err
	}
	defer release()
	rollbackCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = s.rollbackRecordLocked(rollbackCtx, rec)
	cancel()
	if err == nil {
		rec.Result.RolledBack = true
		rec.Result.DiskRestored = false
		rec.Result.HubPending = false
		rec.Result.HubCompleted = false
		rec.Result.ErrorCode = CodeRestoreFailed
		rec.Result.Error = "interrupted restore recovered by rollback to pre-restore state"
		AppendStage(rec, StageFailed, s.now())
		s.deleteRecordArtifacts(rec.Request.IdempotencyKey, *rec)
		rec.Recovery = nil
		delete(s.blocked, rec.Request.WorktreeID)
		return nil
	}
	rec.Result.RolledBack = false
	rec.Result.DiskRestored = false
	rec.Result.HubPending = false
	rec.Result.ErrorCode = CodeRecoveryRequired
	rec.Result.Error = fmt.Sprintf("interrupted restore recovery failed: %v", err)
	rec.Result.Stage = StageFailed
	rec.Result.UpdatedAt = s.now().UTC()
	s.blocked[rec.Request.WorktreeID] = rec.Result.Error
	return errors.New(rec.Result.Error)
}

// ReconcileInterrupted repairs durable records left in an intermediate stage by
// a node crash. It deterministically rolls each back to its captured original
// state (refs, HEAD, index, working tree, protected files) and marks the record
// failed so nothing is silently left half-restored.
func (s *Service) ReconcileInterrupted(ctx context.Context) error {
	if s == nil || s.store == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.store.ListRecords()
	if err != nil {
		return err
	}
	var errs []error
	for i := range records {
		rec := records[i]
		if !isInterruptedRecord(rec) {
			continue
		}
		// Formatting validation already succeeded during ListRecords.
		if err := s.reconcileRecordLocked(ctx, &rec); err != nil {
			errs = append(errs, err)
		}
		if saveErr := s.store.Save(rec); saveErr != nil {
			errs = append(errs, fmt.Errorf("persist reconciled record %s: %w", rec.Request.IdempotencyKey, saveErr))
		}
	}
	return errors.Join(errs...)
}

func isInterruptedRecord(rec Record) bool {
	if rec.Recovery == nil {
		return false
	}
	switch rec.Result.Stage {
	case StagePending, StageSafetySnapshot, StageRestoringGit, StageSwitchingBranch:
		return true
	default:
		return false
	}
}

// Complete marks the Hub conversation branch restoration finished for an
// accepted idempotency key. Repeating it is a no-op returning the same result.
func (s *Service) Complete(key string) (Result, int, *ErrorBody) {
	return s.CompleteContext(context.Background(), key)
}

// CompleteContext is Complete bounded by the caller's operation deadline.
func (s *Service) CompleteContext(ctx context.Context, key string) (Result, int, *ErrorBody) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, http.StatusGatewayTimeout, &ErrorBody{Code: CodeRestoreFailed, Message: err.Error(), Key: strings.TrimSpace(key)}
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return Result{}, http.StatusBadRequest, &ErrorBody{
			Code: CodeInvalidRequest, Message: "idempotency_key is required",
		}
	}
	if s.store == nil {
		return Result{}, http.StatusServiceUnavailable, &ErrorBody{
			Code: CodeRestoreFailed, Message: "worktree restore is not configured on this node",
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Get(key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Result{}, http.StatusNotFound, &ErrorBody{
				Code: CodeNotFound, Message: "restore record not found", Key: key,
			}
		}
		return Result{}, http.StatusInternalServerError, &ErrorBody{
			Code: CodeRestoreFailed, Message: err.Error(), Key: key,
		}
	}
	switch {
	case rec.Result.Stage == StageDone && rec.Result.HubCompleted:
		return rec.Result.Clone(), http.StatusOK, nil
	case rec.Result.DiskRestored && (rec.Result.Stage == StageAwaitingHub || rec.Result.HubPending):
		if rec.Recovery != nil {
			verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := gitops.CheckWorktreeIdentity(verifyCtx, rec.Recovery.WorktreeDir, rec.Recovery.Identity)
			if err == nil {
				err = gitops.VerifyCheckoutState(verifyCtx, rec.Recovery.WorktreeDir, rec.Recovery.Target)
			}
			cancel()
			if err != nil {
				err = fmt.Errorf("%w: %v", ErrStateDiverged, err)
				return Result{}, http.StatusConflict, &ErrorBody{
					Code: CodeStateDiverged, Message: err.Error(), Stage: rec.Result.Stage, Key: key,
				}
			}
		}
		now := s.now().UTC()
		rec.Result.HubPending = false
		rec.Result.HubCompleted = true
		rec.Result.CompletedAt = &now
		AppendStage(&rec, StageDone, now)
		if err := s.store.Save(rec); err != nil {
			return Result{}, http.StatusInternalServerError, &ErrorBody{
				Code: CodeRestoreFailed, Message: err.Error(), Key: key,
			}
		}
		s.deleteRecordArtifacts(key, rec)
		rec.Recovery = nil
		_ = s.store.Save(rec)
		return rec.Result.Clone(), http.StatusOK, nil
	default:
		return Result{}, http.StatusConflict, &ErrorBody{
			Code:    CodeRestoreFailed,
			Message: fmt.Sprintf("restore is not awaiting Hub completion (stage=%s)", rec.Result.Stage),
			Stage:   rec.Result.Stage, Key: key,
		}
	}
}

// Status returns the durable record for key, including an awaiting_hub partial
// state after a node restart.
func (s *Service) Status(key string) (Result, int, *ErrorBody) {
	return s.StatusContext(context.Background(), key)
}

// StatusContext is Status bounded by the caller's operation deadline.
func (s *Service) StatusContext(ctx context.Context, key string) (Result, int, *ErrorBody) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, http.StatusGatewayTimeout, &ErrorBody{Code: CodeRestoreFailed, Message: err.Error(), Key: strings.TrimSpace(key)}
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return Result{}, http.StatusBadRequest, &ErrorBody{
			Code: CodeInvalidRequest, Message: "idempotency_key is required",
		}
	}
	if s.store == nil {
		return Result{}, http.StatusServiceUnavailable, &ErrorBody{
			Code: CodeRestoreFailed, Message: "worktree restore is not configured on this node",
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Get(key)
	if err != nil {
		status := http.StatusInternalServerError
		code := CodeRestoreFailed
		if errors.Is(err, ErrNotFound) {
			status = http.StatusNotFound
			code = CodeNotFound
		}
		return Result{}, status, &ErrorBody{Code: code, Message: err.Error(), Key: key}
	}
	return rec.Result.Clone(), http.StatusOK, nil
}

// MapResolveError maps resolver sentinel errors to stable HTTP status/code.
func MapResolveError(err error) (int, string) {
	switch {
	case errors.Is(err, ErrStaleFencing):
		return http.StatusConflict, CodeStaleFencing
	case errors.Is(err, ErrFencingExpired):
		return http.StatusConflict, CodeFencingExpired
	case errors.Is(err, ErrWrongWorktree):
		return http.StatusNotFound, CodeWrongWorktree
	case errors.Is(err, ErrWorktreeBusy):
		return http.StatusConflict, CodeWorktreeBusy
	default:
		return http.StatusConflict, CodeRestoreFailed
	}
}

func mapPrepareError(err error) (int, string) {
	switch {
	case errors.Is(err, gitops.ErrProtectedCollision):
		return http.StatusConflict, CodeProtectedCollision
	case errors.Is(err, gitops.ErrWorktreeIdentityMismatch):
		return http.StatusUnprocessableEntity, CodeWrongWorktree
	default:
		return http.StatusUnprocessableEntity, CodeRestoreFailed
	}
}

func restoreSafetyID(req Request) string {
	sum := sha256.Sum256([]byte(req.IdempotencyKey + "\x00" + req.CheckpointID))
	return "safety-" + hex.EncodeToString(sum[:12])
}

func protectedArtifactKind(path string) string {
	sum := sha256.Sum256([]byte(path))
	return "protected-" + hex.EncodeToString(sum[:16])
}

func fileMode(mode uint32) os.FileMode {
	return os.FileMode(mode)
}

func (s *Service) savePlanArtifacts(key string, plan *gitops.RestorePlan) error {
	if plan.Original.IndexExists {
		if err := s.store.SaveArtifact(key, "index", plan.IndexData); err != nil {
			return err
		}
	}
	for _, backup := range plan.ProtectedBackups {
		if err := s.store.SaveArtifact(key, protectedArtifactKind(backup.Path), backup.Data); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) deletePlanArtifacts(key string, plan *gitops.RestorePlan) {
	if plan == nil {
		return
	}
	if plan.Original.IndexExists {
		s.store.DeleteArtifact(key, "index")
	}
	for _, backup := range plan.ProtectedBackups {
		s.store.DeleteArtifact(key, protectedArtifactKind(backup.Path))
	}
}

func (s *Service) deleteRecordArtifacts(key string, rec Record) {
	if rec.Recovery != nil {
		if rec.Recovery.Original.IndexExists {
			s.store.DeleteArtifact(key, "index")
		}
		for _, p := range rec.Recovery.Protected {
			if p.Tracked {
				s.store.DeleteArtifact(key, protectedArtifactKind(p.Path))
			}
		}
	}
	if rec.Result.SafetySnapshot != nil && rec.Result.SafetySnapshot.RefName != "" {
		// Safety refs stay anchored intentionally for audit/recovery.
	}
}
