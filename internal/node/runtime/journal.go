package runtime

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
)

// ClaimState is the outcome of asking the execution journal to reserve one
// approved tool execution.
type ClaimState int

const (
	// ClaimCreated means this process durably owns the execution claim and may
	// run the tool once.
	ClaimCreated ClaimState = iota + 1
	// ClaimCompleted means the same execution already finished and its stored
	// result must be reconciled/pushed without executing the tool again.
	ClaimCompleted
	// ClaimInFlight means a previous process claimed the same execution but
	// never recorded a completion. It is ambiguous whether the external side
	// effect happened, so the safe path is fail-closed with no replay.
	ClaimInFlight
	// ClaimConflict means the same approval/block was already claimed for a
	// different tool/args identity and must not execute.
	ClaimConflict
)

// ExecutionClaim identifies one approved tool execution. ArgumentsFingerprint
// is the canonical JSON fingerprint of the effective arguments (including any
// human-approved modification).
type ExecutionClaim struct {
	ApprovalID           string `json:"approval_id"`
	ToolCallID           string `json:"tool_call_id"`
	BlockID              string `json:"block_id"`
	ToolName             string `json:"tool_name"`
	ArgumentsFingerprint string `json:"arguments_fingerprint"`
}

// ExecutionRecord is the durable journal entry for one approval.
type ExecutionRecord struct {
	ExecutionClaim
	Status      string      `json:"status"` // claimed | completed
	Result      *ToolResult `json:"result,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	CompletedAt *time.Time  `json:"completed_at,omitempty"`
}

// ExecutionJournal provides per-approval at-most-once execution claims and
// result reconciliation across node restarts.
type ExecutionJournal interface {
	LookupExecution(ctx context.Context, approvalID string) (ExecutionRecord, bool, error)
	ClaimExecution(ctx context.Context, claim ExecutionClaim) (ExecutionRecord, ClaimState, error)
	// CompleteExecution persists completion and returns the authoritative
	// completed result (which may come from a prior completion reconciled after
	// an ambiguous RPC error).
	CompleteExecution(ctx context.Context, approvalID string, result ToolResult) (ToolResult, error)
}

// syncDirForJournal is a test seam for fault-injecting directory fsync.
var syncDirForJournal = syncDir

// FileExecutionJournal stores one JSON record per approval under
// <stateDir>/approval-journal/<sessionID>/. Writes are fsynced and atomically
// renamed, and containing directories are fsynced after create/rename so a node
// restart sees either the old or the new record even after power loss.
type FileExecutionJournal struct {
	mu      sync.Mutex
	dir     string
	now     func() time.Time
	syncDir func(string) error
}

// NewFileExecutionJournal constructs a durable journal rooted at stateDir.
func NewFileExecutionJournal(stateDir, sessionID string) (*FileExecutionJournal, error) {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return nil, errors.New("runtime: execution journal requires a state directory")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("runtime: execution journal requires a session id")
	}
	dir := filepath.Join(stateDir, "approval-journal", safeJournalComponent(sessionID))
	j := &FileExecutionJournal{dir: dir, now: time.Now, syncDir: syncDirForJournal}
	if err := mkdirAllSync(dir, 0o700, j.syncDirectory); err != nil {
		return nil, fmt.Errorf("runtime: create execution journal dir: %w", err)
	}
	return j, nil
}

func (j *FileExecutionJournal) syncDirectory(path string) error {
	if j.syncDir != nil {
		return j.syncDir(path)
	}
	return syncDir(path)
}

// mkdirAllSync creates missing directories one level at a time and fsyncs each
// new directory entry plus the containing directory. os.MkdirAll alone leaves
// the new directory entry unreferenced after a power loss even if later file
// content is fsynced.
func mkdirAllSync(path string, perm os.FileMode, syncFn func(string) error) error {
	clean := filepath.Clean(path)
	if info, err := os.Stat(clean); err == nil {
		if info.IsDir() {
			return nil
		}
		return fmt.Errorf("path %s exists and is not a directory", clean)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var missing []string
	cur := clean
	for {
		if _, err := os.Stat(cur); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append([]string{cur}, missing...)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for _, dir := range missing {
		if err := os.Mkdir(dir, perm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := syncFn(filepath.Dir(dir)); err != nil {
			return fmt.Errorf("sync parent of %s: %w", dir, err)
		}
		if err := syncFn(dir); err != nil {
			return fmt.Errorf("sync %s: %w", dir, err)
		}
	}
	return nil
}

func (j *FileExecutionJournal) pathFor(approvalID string) (string, error) {
	id := strings.TrimSpace(approvalID)
	if id == "" {
		return "", errors.New("runtime: execution journal requires an approval id")
	}
	return filepath.Join(j.dir, safeJournalComponent(id)+".json"), nil
}

func safeJournalComponent(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "_"
	}
	return out
}

// LookupExecution returns the durable journal record, if one exists, without
// creating a claim or executing anything.
func (j *FileExecutionJournal) LookupExecution(ctx context.Context, approvalID string) (ExecutionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return ExecutionRecord{}, false, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	path, err := j.pathFor(approvalID)
	if err != nil {
		return ExecutionRecord{}, false, err
	}
	return j.readRecord(path)
}

func (j *FileExecutionJournal) ClaimExecution(ctx context.Context, claim ExecutionClaim) (ExecutionRecord, ClaimState, error) {
	if err := ctx.Err(); err != nil {
		return ExecutionRecord{}, 0, err
	}
	if strings.TrimSpace(claim.ApprovalID) == "" ||
		strings.TrimSpace(claim.ToolCallID) == "" ||
		strings.TrimSpace(claim.ToolName) == "" ||
		strings.TrimSpace(claim.ArgumentsFingerprint) == "" {
		return ExecutionRecord{}, 0, errors.New("runtime: execution claim is missing identity fields")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	path, err := j.pathFor(claim.ApprovalID)
	if err != nil {
		return ExecutionRecord{}, 0, err
	}
	existing, exists, err := j.readRecord(path)
	if err != nil {
		return ExecutionRecord{}, ClaimInFlight, fmt.Errorf("runtime: read execution claim: %w", err)
	}
	if exists {
		if existing.ExecutionClaim != claim {
			return existing, ClaimConflict, fmt.Errorf(
				"runtime: approval %s was already claimed for a different tool/arguments identity",
				claim.ApprovalID)
		}
		switch existing.Status {
		case "completed":
			return existing, ClaimCompleted, nil
		case "claimed", "":
			return existing, ClaimInFlight, nil
		default:
			return existing, ClaimInFlight, fmt.Errorf("runtime: approval %s has unknown journal status %q", claim.ApprovalID, existing.Status)
		}
	}

	record := ExecutionRecord{
		ExecutionClaim: claim,
		Status:         "claimed",
		CreatedAt:      j.now().UTC(),
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return ExecutionRecord{}, 0, err
	}
	// O_EXCL makes the claim creation atomic across concurrent processes that
	// share the state directory.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// Another writer won the claim; re-read and classify its record.
			winner, ok, readErr := j.readRecord(path)
			if readErr != nil {
				return ExecutionRecord{}, ClaimInFlight, fmt.Errorf("runtime: read raced execution claim: %w", readErr)
			}
			if !ok {
				return ExecutionRecord{}, ClaimInFlight, errors.New("runtime: raced execution claim disappeared")
			}
			if winner.ExecutionClaim != claim {
				return winner, ClaimConflict, fmt.Errorf("runtime: approval %s was claimed concurrently for a different identity", claim.ApprovalID)
			}
			if winner.Status == "completed" {
				return winner, ClaimCompleted, nil
			}
			return winner, ClaimInFlight, nil
		}
		return ExecutionRecord{}, 0, fmt.Errorf("runtime: create execution claim: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return ExecutionRecord{}, 0, fmt.Errorf("runtime: write execution claim: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return ExecutionRecord{}, 0, fmt.Errorf("runtime: sync execution claim: %w", err)
	}
	if err := file.Close(); err != nil {
		return ExecutionRecord{}, 0, fmt.Errorf("runtime: close execution claim: %w", err)
	}
	if err := j.syncDirectory(filepath.Dir(path)); err != nil {
		return ExecutionRecord{}, 0, fmt.Errorf("runtime: sync execution claim directory: %w", err)
	}
	return record, ClaimCreated, nil
}

func (j *FileExecutionJournal) CompleteExecution(ctx context.Context, approvalID string, result ToolResult) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	path, err := j.pathFor(approvalID)
	if err != nil {
		return ToolResult{}, err
	}
	record, exists, err := j.readRecord(path)
	if err != nil {
		return ToolResult{}, fmt.Errorf("runtime: read execution claim for completion: %w", err)
	}
	if !exists {
		return ToolResult{}, fmt.Errorf("runtime: execution claim %s does not exist", approvalID)
	}
	if record.Status == "completed" && record.Result != nil {
		return *record.Result, nil
	}
	now := j.now().UTC()
	record.Status = "completed"
	record.Result = &result
	record.CompletedAt = &now
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return ToolResult{}, err
	}
	tmp, err := os.CreateTemp(j.dir, ".claim-*.tmp")
	if err != nil {
		return ToolResult{}, fmt.Errorf("runtime: create completion temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return ToolResult{}, err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return ToolResult{}, fmt.Errorf("runtime: write execution completion: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return ToolResult{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ToolResult{}, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return ToolResult{}, fmt.Errorf("runtime: persist execution completion: %w", err)
	}
	if err := j.syncDirectory(filepath.Dir(path)); err != nil {
		return ToolResult{}, fmt.Errorf("runtime: sync execution completion directory: %w", err)
	}
	return result, nil
}

func (j *FileExecutionJournal) readRecord(path string) (ExecutionRecord, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ExecutionRecord{}, false, nil
		}
		return ExecutionRecord{}, false, err
	}
	var record ExecutionRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return ExecutionRecord{}, true, fmt.Errorf("corrupt execution journal %s: %w", filepath.Base(path), err)
	}
	return record, true, nil
}
