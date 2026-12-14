// Package worktreerestore defines the node-local worktree restore protocol
// shared by agent-node's local service and the desktop nodeclient.
package worktreerestore

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Restore stages reported by the node-local service. The durable record keeps
// the full transition history so a desktop (or a restarted node) can tell how
// far an accepted restore progressed.
const (
	StagePending         = "pending"
	StageSafetySnapshot  = "safety_snapshot"
	StageRestoringGit    = "restoring_git"
	StageSwitchingBranch = "switching_branch"
	StageAwaitingHub     = "awaiting_hub"
	StageDone            = "done"
	StageFailed          = "failed"
)

// RestoreHTTPTimeout bounds one restore Git operation server-side.
const RestoreHTTPTimeout = 2 * time.Minute

// Machine-readable error codes returned by the local service. Validation
// failures use non-2xx HTTP statuses and never mutate the worktree.
const (
	CodeInvalidRequest      = "invalid_request"
	CodeStaleFencing        = "stale_fencing_token"
	CodeFencingExpired      = "fencing_expired"
	CodeWrongWorktree       = "wrong_worktree"
	CodeIdempotencyConflict = "idempotency_conflict"
	CodeRestoreFailed       = "restore_failed"
	CodeNotFound            = "not_found"
	CodeWorktreeBusy        = "worktree_busy"
	CodeStateDiverged       = "state_diverged"
	CodeProtectedCollision  = "protected_path_collision"
	CodeRecoveryRequired    = "recovery_required"
	CodePayloadTooLarge     = "payload_too_large"
)

// Resolver/runtime sentinel errors. They are wrapped with context so callers
// can use errors.Is while the service maps them to stable HTTP error codes.
var (
	ErrStaleFencing        = errors.New("worktree restore: stale fencing token")
	ErrFencingExpired      = errors.New("worktree restore: fencing token expired")
	ErrWrongWorktree       = errors.New("worktree restore: worktree not hosted by this node")
	ErrIdempotencyConflict = errors.New("worktree restore: idempotency key reused with a different request")
	ErrWorktreeBusy        = errors.New("worktree restore: worktree is busy with an active execution")
	ErrStateDiverged       = errors.New("worktree restore: checkout diverged from stored restore target")
	ErrRecoveryRequired    = errors.New("worktree restore: interrupted restore requires recovery before further changes")
)

// Request is the node-local restore request. It carries the target checkpoint
// Git state plus the lease fence and idempotency key supplied by Desktop.
type Request struct {
	WorktreeID         string `json:"worktree_id"`
	SessionID          string `json:"session_id"`
	CheckpointID       string `json:"checkpoint_id"`
	TargetTreeSHA      string `json:"target_tree_sha"`
	TargetHeadSHA      string `json:"target_head_sha"`
	TargetBranchName   string `json:"target_branch_name,omitempty"`
	TargetHeadDetached bool   `json:"target_head_detached,omitempty"`
	FencingToken       int64  `json:"fencing_token"`
	IdempotencyKey     string `json:"idempotency_key"`
}

// Normalize trims whitespace from string fields and returns the cleaned value.
func (r Request) Normalize() Request {
	r.WorktreeID = strings.TrimSpace(r.WorktreeID)
	r.SessionID = strings.TrimSpace(r.SessionID)
	r.CheckpointID = strings.TrimSpace(r.CheckpointID)
	r.TargetTreeSHA = strings.TrimSpace(r.TargetTreeSHA)
	r.TargetHeadSHA = strings.TrimSpace(r.TargetHeadSHA)
	r.TargetBranchName = strings.TrimSpace(r.TargetBranchName)
	r.IdempotencyKey = strings.TrimSpace(r.IdempotencyKey)
	return r
}

// Validate checks required fields before the service does any work.
func (r Request) Validate() error {
	switch {
	case r.WorktreeID == "":
		return errors.New("worktree_id is required")
	case r.SessionID == "":
		return errors.New("session_id is required")
	case r.CheckpointID == "":
		return errors.New("checkpoint_id is required")
	case r.TargetTreeSHA == "":
		return errors.New("target_tree_sha is required")
	case r.IdempotencyKey == "":
		return errors.New("idempotency_key is required")
	case len(r.IdempotencyKey) > 160:
		return errors.New("idempotency_key exceeds 160 characters")
	case r.FencingToken < 0:
		return errors.New("fencing_token must be non-negative")
	}
	return nil
}

// SameTarget reports whether two requests describe the same restore target.
func (a Request) SameTarget(b Request) bool {
	return a == b
}

// SafetySnapshot is the Git state captured before the restore. It is durable
// so a failed restore can be rolled back or recovered after a node restart.
type SafetySnapshot struct {
	BranchName   string `json:"branch_name,omitempty"`
	HeadDetached bool   `json:"head_detached,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
	TreeSHA      string `json:"tree_sha,omitempty"`
	StageTreeSHA string `json:"stage_tree_sha,omitempty"`
	RefName      string `json:"ref_name,omitempty"`
}

// StageEvent records when a restore entered a stage.
type StageEvent struct {
	Stage string    `json:"stage"`
	At    time.Time `json:"at"`
}

// Result is the durable restore record returned by the local service. It is
// also the GET status payload and is safe to persist across node restarts.
type Result struct {
	IdempotencyKey   string          `json:"idempotency_key"`
	WorktreeID       string          `json:"worktree_id"`
	SessionID        string          `json:"session_id"`
	CheckpointID     string          `json:"checkpoint_id"`
	Stage            string          `json:"stage"`
	DiskRestored     bool            `json:"disk_restored"`
	HubPending       bool            `json:"hub_pending"`
	HubCompleted     bool            `json:"hub_completed,omitempty"`
	RolledBack       bool            `json:"rolled_back,omitempty"`
	SafetySnapshot   *SafetySnapshot `json:"safety_snapshot,omitempty"`
	RemovedUntracked []string        `json:"removed_untracked,omitempty"`
	AbortedMerge     bool            `json:"aborted_merge,omitempty"`
	AbortedRebase    bool            `json:"aborted_rebase,omitempty"`
	ErrorCode        string          `json:"error_code,omitempty"`
	Error            string          `json:"error,omitempty"`
	Stages           []StageEvent    `json:"stages,omitempty"`
	StartedAt        time.Time       `json:"started_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	CompletedAt      *time.Time      `json:"completed_at,omitempty"`
}

// Complete reports whether both the disk restore and Hub completion are done.
func (r Result) Complete() bool {
	return r.DiskRestored && !r.HubPending && r.HubCompleted && r.Stage == StageDone && r.ErrorCode == ""
}

// Clone returns a deep copy safe to hand to callers.
func (r Result) Clone() Result {
	out := r
	if r.SafetySnapshot != nil {
		s := *r.SafetySnapshot
		out.SafetySnapshot = &s
	}
	out.RemovedUntracked = append([]string(nil), r.RemovedUntracked...)
	out.Stages = append([]StageEvent(nil), r.Stages...)
	if r.CompletedAt != nil {
		t := *r.CompletedAt
		out.CompletedAt = &t
	}
	return out
}

// ErrorBody is the JSON error payload returned by the local service.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"error"`
	Stage   string `json:"stage,omitempty"`
	Key     string `json:"idempotency_key,omitempty"`
}

// Error implements error for decoding remote failures in tests/clients.
func (e ErrorBody) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}
