package worktreerestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Issue kinds reported by InspectState.
const (
	IssueCorruptRecord     = "corrupt_record"
	IssueUnreadable        = "unreadable"
	IssueUnresolvedRestore = "unresolved_restore"
	IssueOrphanArtifact    = "orphan_artifact"
	IssueLeftoverTemp      = "leftover_temp"
)

// StateIssue is one diagnostic entry produced while inspecting the durable
// restore-state directory. Diagnostics never contain secret material.
type StateIssue struct {
	Kind       string `json:"kind"`
	WorktreeID string `json:"worktree_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Stage      string `json:"stage,omitempty"`
	Path       string `json:"path,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// String renders a concise, actionable issue line.
func (i StateIssue) String() string {
	var parts []string
	parts = append(parts, i.Kind)
	if i.WorktreeID != "" {
		parts = append(parts, "worktree="+i.WorktreeID)
	}
	if i.SessionID != "" {
		parts = append(parts, "session="+i.SessionID)
	}
	if i.Stage != "" {
		parts = append(parts, "stage="+i.Stage)
	}
	if i.Path != "" {
		parts = append(parts, "path="+i.Path)
	}
	if i.Detail != "" {
		parts = append(parts, i.Detail)
	}
	return strings.Join(parts, ": ")
}

// StateInspection is the fail-closed classification of restore-state records
// and artifacts. Any issue blocks either its worktree or every worktree.
type StateInspection struct {
	StateDir         string                  `json:"state_dir"`
	Issues           []StateIssue            `json:"issues,omitempty"`
	BlockedWorktrees map[string][]StateIssue `json:"blocked_worktrees,omitempty"`
	GlobalIssues     []StateIssue            `json:"global_issues,omitempty"`
}

// HasBlocking reports whether any restore-state issue blocks execution.
func (s StateInspection) HasBlocking() bool {
	return len(s.Issues) > 0
}

// BlockedForWorktree returns global issues plus issues scoped to worktreeID.
// Corrupt/unreadable state has no trustworthy worktree attribution and
// therefore blocks every worktree (fail closed).
func (s StateInspection) BlockedForWorktree(worktreeID string) []StateIssue {
	worktreeID = strings.TrimSpace(worktreeID)
	out := make([]StateIssue, 0, len(s.GlobalIssues)+len(s.BlockedWorktrees[worktreeID]))
	out = append(out, s.GlobalIssues...)
	if worktreeID != "" {
		out = append(out, s.BlockedWorktrees[worktreeID]...)
	}
	return out
}

// CheckWorktree returns a QuarantineError when worktreeID must not execute.
func (s StateInspection) CheckWorktree(worktreeID string) error {
	issues := s.BlockedForWorktree(worktreeID)
	if len(issues) == 0 {
		return nil
	}
	return &QuarantineError{StateDir: s.StateDir, WorktreeID: strings.TrimSpace(worktreeID), Issues: issues}
}

// ActionableSummary renders a single-line summary suitable for status/error
// surfaces (for example the daemon /v1/status last_error field).
func (s StateInspection) ActionableSummary() string {
	if len(s.Issues) == 0 {
		return ""
	}
	return quarantineMessage(s.StateDir, "", s.Issues)
}

// QuarantineError explains why execution for a worktree was blocked and how to
// resolve it safely. It never instructs the caller to delete state.
type QuarantineError struct {
	StateDir   string
	WorktreeID string
	Issues     []StateIssue
}

func (e *QuarantineError) Error() string {
	if e == nil {
		return ""
	}
	return quarantineMessage(e.StateDir, e.WorktreeID, e.Issues)
}

func quarantineMessage(stateDir, worktreeID string, issues []StateIssue) string {
	scope := "all worktrees"
	if strings.TrimSpace(worktreeID) != "" {
		scope = "worktree " + strings.TrimSpace(worktreeID)
	}
	const maxIssues = 8
	rendered := make([]string, 0, min(len(issues), maxIssues)+1)
	for i, issue := range issues {
		if i >= maxIssues {
			rendered = append(rendered, fmt.Sprintf("... (+%d more)", len(issues)-maxIssues))
			break
		}
		rendered = append(rendered, issue.String())
	}
	return fmt.Sprintf("worktree restore state quarantined: production build has destructive restore disabled and will not reconcile; %d unresolved/corrupt item(s) at %s block %s (state/artifacts preserved): %s; inspect and resolve manually (or with a development build after backup) before resuming execution",
		len(issues), stateDir, scope, strings.Join(rendered, "; "))
}

// InspectState reads dir without mutating it and reports unresolved restores,
// leftover artifacts, and corrupt/unreadable records. A missing directory is
// clean. Corrupt/unreadable state is global so affected execution fails closed
// instead of guessing a worktree.
func InspectState(dir string) StateInspection {
	dir = strings.TrimSpace(dir)
	out := StateInspection{
		StateDir:         dir,
		BlockedWorktrees: map[string][]StateIssue{},
	}
	if dir == "" {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return out
		}
		out.add(StateIssue{Kind: IssueUnreadable, Path: ".", Detail: "read restore state dir: " + err.Error()})
		return out
	}

	keyWorktrees := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(dir, name)
		if name == "artifacts" {
			if !entry.IsDir() {
				out.add(StateIssue{Kind: IssueCorruptRecord, Path: name, Detail: "artifacts entry is not a directory"})
				continue
			}
			inspectArtifacts(&out, full, keyWorktrees)
			continue
		}
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") {
			out.add(StateIssue{Kind: IssueLeftoverTemp, Path: name, Detail: "leftover temporary restore file"})
			continue
		}
		if entry.IsDir() {
			out.add(StateIssue{Kind: IssueCorruptRecord, Path: name, Detail: "unexpected directory in restore state"})
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			out.add(StateIssue{Kind: IssueCorruptRecord, Path: name, Detail: "unexpected file in restore state"})
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			out.add(StateIssue{Kind: IssueUnreadable, Path: name, Detail: "read restore record: " + err.Error()})
			continue
		}
		var rec Record
		if err := json.Unmarshal(data, &rec); err != nil {
			out.add(StateIssue{Kind: IssueCorruptRecord, Path: name, Detail: "decode restore record: " + err.Error()})
			continue
		}
		key := strings.TrimSpace(rec.Request.IdempotencyKey)
		resultKey := strings.TrimSpace(rec.Result.IdempotencyKey)
		worktreeID := strings.TrimSpace(rec.Request.WorktreeID)
		if worktreeID == "" {
			worktreeID = strings.TrimSpace(rec.Result.WorktreeID)
		}
		if key == "" || resultKey == "" || key != resultKey {
			out.add(StateIssue{
				Kind: IssueCorruptRecord, WorktreeID: worktreeID, Path: name,
				Detail: "record idempotency keys are missing or mismatched",
			})
			continue
		}
		keyHash := sha256.Sum256([]byte(key))
		keyHashHex := hex.EncodeToString(keyHash[:])
		if name != keyHashHex+".json" {
			out.add(StateIssue{
				Kind: IssueCorruptRecord, WorktreeID: worktreeID, Path: name,
				Detail: "record filename does not match idempotency key hash",
			})
			continue
		}
		keyWorktrees[keyHashHex] = worktreeID
		if !recordResolved(rec) {
			detail := "interrupted/unresolved restore"
			if rec.Result.DiskRestored {
				detail += " (checkout mutation recorded)"
			}
			if rec.Recovery != nil {
				detail += " with recovery state"
			}
			if rec.Result.Stage == StageFailed && !rec.Result.RolledBack {
				detail += " after failed rollback"
			}
			out.add(StateIssue{
				Kind:       IssueUnresolvedRestore,
				WorktreeID: worktreeID,
				SessionID:  strings.TrimSpace(rec.Request.SessionID),
				Stage:      strings.TrimSpace(rec.Result.Stage),
				Path:       name,
				Detail:     detail,
			})
		}
	}

	sort.SliceStable(out.Issues, func(i, j int) bool {
		if out.Issues[i].Path == out.Issues[j].Path {
			return out.Issues[i].Kind < out.Issues[j].Kind
		}
		return out.Issues[i].Path < out.Issues[j].Path
	})
	return out
}

func (s *StateInspection) add(issue StateIssue) {
	s.Issues = append(s.Issues, issue)
	if strings.TrimSpace(issue.WorktreeID) == "" {
		s.GlobalIssues = append(s.GlobalIssues, issue)
		return
	}
	if s.BlockedWorktrees == nil {
		s.BlockedWorktrees = map[string][]StateIssue{}
	}
	s.BlockedWorktrees[issue.WorktreeID] = append(s.BlockedWorktrees[issue.WorktreeID], issue)
}

func inspectArtifacts(out *StateInspection, dir string, keyWorktrees map[string]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		out.add(StateIssue{Kind: IssueUnreadable, Path: "artifacts", Detail: "read restore artifacts dir: " + err.Error()})
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		rel := filepath.Join("artifacts", name)
		if entry.IsDir() {
			out.add(StateIssue{Kind: IssueCorruptRecord, Path: rel, Detail: "unexpected directory in restore artifacts"})
			continue
		}
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") {
			out.add(StateIssue{Kind: IssueLeftoverTemp, Path: rel, Detail: "leftover temporary restore artifact"})
			continue
		}
		worktreeID := ""
		prefix := name
		if i := strings.IndexByte(name, '-'); i > 0 {
			prefix = name[:i]
		}
		worktreeID = keyWorktrees[prefix]
		kind := IssueOrphanArtifact
		detail := "unreconciled restore artifact; state preserved"
		f, openErr := os.Open(filepath.Join(dir, name))
		if openErr != nil {
			kind = IssueUnreadable
			detail = "read restore artifact: " + openErr.Error()
		} else {
			_ = f.Close()
		}
		out.add(StateIssue{Kind: kind, WorktreeID: worktreeID, Path: rel, Detail: detail})
	}
}

// recordResolved reports whether a durable restore record is safely terminal.
// Anything intermediate, partially applied, failed without a verified
// rollback, or unrecognized stays unresolved and fails closed.
func recordResolved(rec Record) bool {
	stage := strings.TrimSpace(rec.Result.Stage)
	if rec.Recovery != nil {
		return false
	}
	switch stage {
	case StageDone:
		return rec.Result.Complete()
	case StageFailed:
		if !rec.Result.RolledBack || rec.Result.ErrorCode == CodeRecoveryRequired {
			return false
		}
		if rec.Result.DiskRestored || rec.Result.HubPending || rec.Result.HubCompleted {
			return false
		}
		return true
	default:
		return false
	}
}
