//go:build agentmesh_restore_dev

package gitops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// protectedHashChunkSize bounds the buffer used to stream protected files
	// through SHA-256 so large files are never loaded wholly into memory.
	protectedHashChunkSize = 64 * 1024
	// protectedBackupCap is the absolute upper bound for an in-memory
	// ProtectedFileBackup payload. It mirrors the default snapshot file limit.
	protectedBackupCap int64 = DefaultMaxFileSizeBytes
)

var (
	// ErrProtectedCollision reports that a destructive restore would overwrite
	// or delete local content that the safety snapshot intentionally excludes.
	ErrProtectedCollision = errors.New("gitops: restore would destroy excluded local content")
	// ErrCheckoutDiverged reports that the current checkout no longer matches
	// the checkpoint target a stored restore claimed to have applied.
	ErrCheckoutDiverged = errors.New("gitops: checkout diverged from restore target")
)

// RestoreOptions configures a staged non-destructive checkpoint restore.
type RestoreOptions struct {
	TargetTreeSHA      string
	TargetBranchName   string
	TargetHeadDetached bool
	TargetHeadSHA      string
	SafetyCheckpointID string
	SkipSafetySnapshot bool
	// MaxFileSizeBytes mirrors SnapshotOptions.MaxFileSizeBytes. Files above
	// this limit are excluded from snapshots and protected from cleanup.
	MaxFileSizeBytes int64
	// OnStage, when set, is called at each restore milestone
	// (safety_snapshot, restoring_git, switching_branch) so a caller can publish
	// progress before the next destructive step begins.
	OnStage func(stage string)
	// Fault is a test seam that fails the restore at a named step
	// (after_read_tree, after_cleanup, after_ref_update, after_head_switch).
	Fault func(step string) error
}

// RestoreResult reports actions taken during RestoreSnapshot.
type RestoreResult struct {
	SafetySnapshot   *SnapshotResult
	AbortedMerge     bool
	AbortedRebase    bool
	RemovedUntracked []string
}

// RestorePlan is the immutable preflight result. It is safe to persist before
// Apply starts so a crash can be reconciled from the safety snapshot, original
// index bytes and protected-path manifest.
type RestorePlan struct {
	RepoDir          string
	Identity         WorktreeIdentity
	Target           RestoreTarget
	Safety           *SnapshotResult
	Original         GitOriginalState
	IndexData        []byte
	Protected        []ProtectedPath
	ProtectedBackups []ProtectedFileBackup
}

// RestoreHooks lets a caller persist stages before each destructive step and
// lets tests inject deterministic failures.
type RestoreHooks struct {
	// BeforeStage is called before the destructive work for stage begins. A
	// non-nil error aborts before that stage mutates the worktree.
	BeforeStage func(stage string) error
	// Fault fails after a named step has completed.
	Fault func(step string) error
}

// RollbackInput is the durable state required to undo an interrupted or failed
// restore.
type RollbackInput struct {
	RepoDir          string
	Identity         WorktreeIdentity
	Original         GitOriginalState
	SafetyTreeSHA    string
	IndexData        []byte
	Protected        []ProtectedPath
	ProtectedBackups []ProtectedFileBackup
}

// RollbackInput reconstructs rollback input from the plan.
func (p *RestorePlan) RollbackInput() RollbackInput {
	if p == nil {
		return RollbackInput{}
	}
	safetyTree := ""
	if p.Safety != nil {
		safetyTree = p.Safety.TreeSHA
	}
	return RollbackInput{
		RepoDir:          p.RepoDir,
		Identity:         p.Identity,
		Original:         p.Original,
		SafetyTreeSHA:    safetyTree,
		IndexData:        append([]byte(nil), p.IndexData...),
		Protected:        append([]ProtectedPath(nil), p.Protected...),
		ProtectedBackups: append([]ProtectedFileBackup(nil), p.ProtectedBackups...),
	}
}

// ValidateWorktree checks that repoDir is the canonical root of an existing Git
// working tree. The node-local restore endpoint calls it before touching disk.
func ValidateWorktree(ctx context.Context, repoDir string) error {
	_, err := InspectWorktree(ctx, repoDir)
	return err
}

// PrepareRestore performs all non-destructive validation and captures the
// safety snapshot, original Git state, raw index backup and protected-path
// manifest before any mutation. It rejects collisions with excluded local
// content so cleanup/reset can never destroy unrecoverable user files.
func PrepareRestore(ctx context.Context, repoDir string, opts RestoreOptions) (*RestorePlan, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("repoDir is required")
	}
	if strings.TrimSpace(opts.TargetTreeSHA) == "" {
		return nil, errors.New("TargetTreeSHA is required")
	}
	if err := validateCommitOrTreeTarget(ctx, repoDir, opts); err != nil {
		return nil, err
	}
	identity, err := InspectWorktree(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	original, indexData, err := captureOriginalState(ctx, repoDir, opts)
	if err != nil {
		return nil, err
	}
	maxSize := opts.MaxFileSizeBytes
	if maxSize <= 0 {
		maxSize = DefaultMaxFileSizeBytes
	}
	protected, backups, err := captureProtectedManifest(ctx, repoDir, opts.TargetTreeSHA, maxSize)
	if err != nil {
		return nil, err
	}

	var safety *SnapshotResult
	if !opts.SkipSafetySnapshot {
		safetyID := strings.TrimSpace(opts.SafetyCheckpointID)
		if safetyID == "" {
			safetyID = "safety-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		}
		s, snapErr := CreateSnapshot(ctx, repoDir, SnapshotOptions{
			CheckpointID:     safetyID,
			AnchorRef:        true,
			MaxFileSizeBytes: maxSize,
		})
		if snapErr != nil {
			return nil, fmt.Errorf("create safety snapshot: %w", snapErr)
		}
		safety = s
	}

	return &RestorePlan{
		RepoDir:  repoDir,
		Identity: identity,
		Target: RestoreTarget{
			TreeSHA:      strings.TrimSpace(opts.TargetTreeSHA),
			BranchName:   strings.TrimSpace(opts.TargetBranchName),
			HeadDetached: opts.TargetHeadDetached,
			HeadSHA:      strings.TrimSpace(opts.TargetHeadSHA),
		},
		Safety:           safety,
		Original:         original,
		IndexData:        indexData,
		Protected:        protected,
		ProtectedBackups: backups,
	}, nil
}

func validateCommitOrTreeTarget(ctx context.Context, repoDir string, opts RestoreOptions) error {
	objType, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-t", opts.TargetTreeSHA)
	if err != nil {
		return fmt.Errorf("verify TargetTreeSHA %q: %w", opts.TargetTreeSHA, err)
	}
	if strings.TrimSpace(objType) != "tree" {
		return fmt.Errorf("TargetTreeSHA %q is %q, expected tree", opts.TargetTreeSHA, strings.TrimSpace(objType))
	}
	if head := strings.TrimSpace(opts.TargetHeadSHA); head != "" {
		headType, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-t", head)
		if err != nil {
			return fmt.Errorf("verify TargetHeadSHA %q: %w", head, err)
		}
		if strings.TrimSpace(headType) != "commit" {
			return fmt.Errorf("TargetHeadSHA %q is %q, expected commit", head, strings.TrimSpace(headType))
		}
	}
	if branch := strings.TrimSpace(opts.TargetBranchName); branch != "" {
		if _, err := runGit(ctx, repoDir, nil, nil, "check-ref-format", "refs/heads/"+branch); err != nil {
			return fmt.Errorf("invalid target branch %q: %w", branch, err)
		}
	}
	return nil
}

func captureOriginalState(ctx context.Context, repoDir string, opts RestoreOptions) (GitOriginalState, []byte, error) {
	state := GitOriginalState{}
	if out, err := runGit(ctx, repoDir, nil, nil, "symbolic-ref", "-q", "HEAD"); err == nil {
		state.HeadRef = strings.TrimSpace(out)
		state.HeadDetached = false
	} else {
		state.HeadDetached = true
	}
	if out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "HEAD"); err == nil {
		state.HeadSHA = strings.TrimSpace(out)
	}
	if out, err := runGit(ctx, repoDir, nil, nil, "write-tree"); err == nil {
		state.IndexTreeSHA = strings.TrimSpace(out)
	}
	indexPath, err := gitPath(ctx, repoDir, "index")
	if err != nil {
		return state, nil, err
	}
	if data, readErr := os.ReadFile(indexPath); readErr == nil {
		state.IndexExists = true
		sum := sha256.Sum256(data)
		state.IndexSHA256 = hex.EncodeToString(sum[:])
		// Caller gets the bytes separately to keep the persisted plan small.
		if err := captureRefBackups(ctx, repoDir, &state, opts); err != nil {
			return state, nil, err
		}
		return state, data, nil
	} else if !os.IsNotExist(readErr) {
		return state, nil, fmt.Errorf("read git index %q: %w", indexPath, readErr)
	}
	if err := captureRefBackups(ctx, repoDir, &state, opts); err != nil {
		return state, nil, err
	}
	return state, nil, nil
}

func captureRefBackups(ctx context.Context, repoDir string, state *GitOriginalState, opts RestoreOptions) error {
	refs := make([]string, 0, 2)
	seen := map[string]struct{}{}
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || !strings.HasPrefix(ref, "refs/") {
			return
		}
		if _, ok := seen[ref]; ok {
			return
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	if !opts.TargetHeadDetached {
		if branch := strings.TrimSpace(opts.TargetBranchName); branch != "" {
			add("refs/heads/" + branch)
		}
		if state.HeadRef != "" {
			add(state.HeadRef)
		}
	}
	sort.Strings(refs)
	for _, ref := range refs {
		sha := ""
		if out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "--quiet", ref); err == nil {
			sha = strings.TrimSpace(out)
		}
		state.Refs = append(state.Refs, GitRefBackup{RefName: ref, SHA: sha})
	}
	return nil
}

type treeEntry struct {
	Mode string
	Type string
	SHA  string
	Path string
}

func treeEntries(ctx context.Context, repoDir, treeSHA string) (map[string]treeEntry, error) {
	raw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-tree", "-r", "-z", treeSHA)
	if err != nil {
		return nil, err
	}
	out := map[string]treeEntry{}
	for _, item := range splitNullTerminated(raw) {
		meta, rel, ok := strings.Cut(item, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		out[rel] = treeEntry{Mode: fields[0], Type: fields[1], SHA: fields[2], Path: rel}
	}
	return out, nil
}

func captureProtectedManifest(ctx context.Context, repoDir, targetTree string, maxSize int64) ([]ProtectedPath, []ProtectedFileBackup, error) {
	trackedRaw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("git ls-files: %w", err)
	}
	untrackedRaw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "--others", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("git ls-files --others: %w", err)
	}
	ignoredRaw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("git ls-files --ignored: %w", err)
	}
	tracked := map[string]struct{}{}
	for _, rel := range splitNullTerminated(trackedRaw) {
		tracked[rel] = struct{}{}
	}
	ignored := map[string]struct{}{}
	for _, rel := range splitNullTerminated(ignoredRaw) {
		ignored[rel] = struct{}{}
	}
	candidates := map[string]struct{}{}
	for _, list := range [][]string{splitNullTerminated(trackedRaw), splitNullTerminated(untrackedRaw), splitNullTerminated(ignoredRaw)} {
		for _, rel := range list {
			candidates[rel] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(candidates))
	for rel := range candidates {
		ordered = append(ordered, rel)
	}
	sort.Strings(ordered)

	targetEntries, err := treeEntries(ctx, repoDir, targetTree)
	if err != nil {
		return nil, nil, fmt.Errorf("list target tree %s: %w", targetTree, err)
	}
	targetPaths := make([]string, 0, len(targetEntries))
	for path := range targetEntries {
		targetPaths = append(targetPaths, path)
	}
	sort.Strings(targetPaths)

	var protected []ProtectedPath
	var backups []ProtectedFileBackup
	backupLimit := protectedBackupLimit(maxSize)
	for _, rel := range ordered {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		info, statErr := os.Lstat(full)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return nil, nil, fmt.Errorf("lstat %q: %w", rel, statErr)
		}
		if info.IsDir() {
			continue
		}
		_, isTracked := tracked[rel]
		_, isIgnored := ignored[rel]
		sensitive := isExcludedSnapshotPath(rel, nil)
		oversized := info.Mode().IsRegular() && info.Size() > maxSize
		if !isIgnored && !sensitive && !oversized {
			continue
		}
		p := ProtectedPath{
			Path:      rel,
			Tracked:   isTracked,
			Ignored:   isIgnored,
			Sensitive: sensitive,
			Oversized: oversized,
			Mode:      uint32(info.Mode().Perm()),
			Size:      info.Size(),
		}
		if info.Mode().IsRegular() {
			sumHex, err := sha256FileStreaming(ctx, full)
			if err != nil {
				return nil, nil, fmt.Errorf("hash protected %q: %w", rel, err)
			}
			p.SHA256 = sumHex
			if isTracked {
				blob, err := runGit(ctx, repoDir, nil, nil, "hash-object", "--", rel)
				if err != nil {
					return nil, nil, fmt.Errorf("hash protected tracked %q: %w", rel, err)
				}
				p.BlobSHA = strings.TrimSpace(blob)
				// In-memory backups are bounded by the snapshot size limit
				// (capped at protectedBackupCap). When a tracked protected file
				// exceeds that limit we deliberately skip the byte backup but
				// still record Size/SHA256/BlobSHA; rollback recreates it from
				// BlobSHA, which collision validation guarantees exists in the
				// target tree's object store.
				if info.Size() <= backupLimit {
					data, backedUp, readErr := readProtectedBackupBounded(full, backupLimit)
					if readErr != nil {
						return nil, nil, fmt.Errorf("read protected %q: %w", rel, readErr)
					}
					if backedUp {
						backups = append(backups, ProtectedFileBackup{Path: rel, Mode: info.Mode().Perm(), Data: data})
					}
				}
			}
		}
		if collision := protectedCollision(rel, isTracked, p.BlobSHA, targetEntries, targetPaths); collision != "" {
			return nil, nil, fmt.Errorf("%w: %s", ErrProtectedCollision, collision)
		}
		protected = append(protected, p)
	}
	return protected, backups, nil
}

func protectedCollision(rel string, tracked bool, blobSHA string, targetEntries map[string]treeEntry, targetPaths []string) string {
	if tracked {
		entry, ok := targetEntries[rel]
		if !ok {
			return fmt.Sprintf("target tree would delete excluded tracked file %q", rel)
		}
		if entry.Type != "blob" || entry.SHA != blobSHA {
			return fmt.Sprintf("target tree would overwrite excluded tracked file %q", rel)
		}
	} else {
		if _, ok := targetEntries[rel]; ok {
			return fmt.Sprintf("target tree path %q collides with excluded local content", rel)
		}
	}
	for _, targetPath := range targetPaths {
		if targetPath == rel {
			continue
		}
		if strings.HasPrefix(targetPath, rel+"/") {
			return fmt.Sprintf("target tree path %q conflicts with excluded local file %q", targetPath, rel)
		}
		if strings.HasPrefix(rel, targetPath+"/") {
			return fmt.Sprintf("target tree file %q conflicts with excluded local path %q", targetPath, rel)
		}
	}
	return ""
}

// protectedBackupLimit returns the maximum protected-file size that may be
// copied into an in-memory ProtectedFileBackup.
func protectedBackupLimit(maxSize int64) int64 {
	if maxSize <= 0 || maxSize > protectedBackupCap {
		return protectedBackupCap
	}
	return maxSize
}

// sha256FileStreaming computes a file's SHA-256 without loading the whole file
// into memory, checking ctx between chunks so huge files remain cancellable.
func sha256FileStreaming(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, protectedHashChunkSize)
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readProtectedBackupBounded reads at most limit bytes. The bool is false when
// the file grew past the limit (or the limit is non-positive), in which case the
// caller skips the in-memory backup rather than allocating unbounded memory.
func readProtectedBackupBounded(path string, limit int64) ([]byte, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, false, nil
	}
	return data, true, nil
}

// writeProtectedFromGitBlob recreates a tracked protected file from its blob
// object without buffering the content in memory.
func writeProtectedFromGitBlob(ctx context.Context, repoDir, rel, blobSHA string, mode os.FileMode) error {
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("rollback create protected dir %q: %w", rel, err)
	}
	tmp, err := os.CreateTemp(dir, ".restore-protected-*.tmp")
	if err != nil {
		return fmt.Errorf("rollback create temp for protected %q: %w", rel, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "blob", blobSHA)
	cmd.Dir = repoDir
	cmd.Stdout = tmp
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		cleanup()
		return fmt.Errorf("rollback read protected %q blob %s: %w (stderr: %s)", rel, blobSHA, err, strings.TrimSpace(stderr.String()))
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return fmt.Errorf("rollback chmod protected %q: %w", rel, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("rollback sync protected %q: %w", rel, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rollback close protected %q: %w", rel, err)
	}
	if err := os.Rename(tmpName, full); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rollback replace protected %q: %w", rel, err)
	}
	return nil
}

// Apply performs the destructive restore using a prepared plan. Hooks let the
// caller persist stage records before each destructive phase and fail closed if
// that persistence fails.
func (p *RestorePlan) Apply(ctx context.Context, hooks RestoreHooks) (*RestoreResult, error) {
	if p == nil {
		return nil, errors.New("restore plan is required")
	}
	if err := CheckWorktreeIdentity(ctx, p.RepoDir, p.Identity); err != nil {
		return nil, err
	}
	objType, err := runGit(ctx, p.RepoDir, nil, nil, "cat-file", "-t", p.Target.TreeSHA)
	if err != nil || strings.TrimSpace(objType) != "tree" {
		return nil, fmt.Errorf("verify TargetTreeSHA %q: %v", p.Target.TreeSHA, err)
	}
	res := &RestoreResult{SafetySnapshot: p.Safety}
	before := func(stage string) error {
		if hooks.BeforeStage == nil {
			return nil
		}
		return hooks.BeforeStage(stage)
	}
	fault := func(step string) error {
		if hooks.Fault == nil {
			return nil
		}
		return hooks.Fault(step)
	}

	if err := before("restoring_git"); err != nil {
		return res, err
	}
	// Abort in-progress merge / rebase / cherry-pick if present.
	if gitPathExists(ctx, p.RepoDir, "MERGE_HEAD") {
		if _, err := runGit(ctx, p.RepoDir, nil, nil, "merge", "--abort"); err != nil {
			return res, fmt.Errorf("abort in-progress merge: %w", err)
		}
		res.AbortedMerge = true
	}
	if gitPathExists(ctx, p.RepoDir, "rebase-merge") || gitPathExists(ctx, p.RepoDir, "rebase-apply") {
		if _, err := runGit(ctx, p.RepoDir, nil, nil, "rebase", "--abort"); err != nil {
			return res, fmt.Errorf("abort in-progress rebase: %w", err)
		}
		res.AbortedRebase = true
	}
	if gitPathExists(ctx, p.RepoDir, "CHERRY_PICK_HEAD") {
		_, _ = runGit(ctx, p.RepoDir, nil, nil, "cherry-pick", "--abort")
	}

	if _, err := runGit(ctx, p.RepoDir, nil, nil, "read-tree", "--reset", "-u", p.Target.TreeSHA); err != nil {
		return res, fmt.Errorf("git read-tree --reset -u %s: %w", p.Target.TreeSHA, err)
	}
	if err := fault("after_read_tree"); err != nil {
		return res, err
	}

	removed, err := cleanupUntracked(ctx, p)
	if err != nil {
		return res, err
	}
	res.RemovedUntracked = removed
	if err := fault("after_cleanup"); err != nil {
		return res, err
	}

	if err := before("switching_branch"); err != nil {
		return res, err
	}
	target := p.Target
	if target.HeadDetached {
		if target.HeadSHA != "" {
			if _, err := runGit(ctx, p.RepoDir, nil, nil, "update-ref", "--no-deref", "HEAD", target.HeadSHA); err != nil {
				return res, fmt.Errorf("restore detached HEAD: %w", err)
			}
		}
		if err := fault("after_ref_update"); err != nil {
			return res, err
		}
		if err := fault("after_head_switch"); err != nil {
			return res, err
		}
	} else if target.BranchName != "" {
		ref := "refs/heads/" + target.BranchName
		if target.HeadSHA != "" {
			if _, err := runGit(ctx, p.RepoDir, nil, nil, "update-ref", ref, target.HeadSHA); err != nil {
				return res, fmt.Errorf("restore branch ref %s: %w", ref, err)
			}
		}
		if err := fault("after_ref_update"); err != nil {
			return res, err
		}
		if _, err := runGit(ctx, p.RepoDir, nil, nil, "symbolic-ref", "HEAD", ref); err != nil {
			return res, fmt.Errorf("restore symbolic-ref HEAD -> %s: %w", ref, err)
		}
		if err := fault("after_head_switch"); err != nil {
			return res, err
		}
	} else if target.HeadSHA != "" {
		curRef, err := runGit(ctx, p.RepoDir, nil, nil, "symbolic-ref", "-q", "HEAD")
		if err == nil && strings.TrimSpace(curRef) != "" {
			if _, uerr := runGit(ctx, p.RepoDir, nil, nil, "update-ref", strings.TrimSpace(curRef), target.HeadSHA); uerr != nil {
				return res, fmt.Errorf("restore current branch ref: %w", uerr)
			}
			if err := fault("after_ref_update"); err != nil {
				return res, err
			}
		} else {
			if _, uerr := runGit(ctx, p.RepoDir, nil, nil, "update-ref", "--no-deref", "HEAD", target.HeadSHA); uerr != nil {
				return res, fmt.Errorf("restore HEAD ref: %w", uerr)
			}
			if err := fault("after_ref_update"); err != nil {
				return res, err
			}
			if err := fault("after_head_switch"); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func cleanupUntracked(ctx context.Context, p *RestorePlan) ([]string, error) {
	// With a safety snapshot, only delete paths the snapshot captured and can
	// therefore recover. Excluded/ignored/protected paths are never deleted.
	var recoverable map[string]treeEntry
	if p.Safety != nil && strings.TrimSpace(p.Safety.TreeSHA) != "" {
		var err error
		recoverable, err = treeEntries(ctx, p.RepoDir, p.Safety.TreeSHA)
		if err != nil {
			return nil, fmt.Errorf("list safety snapshot files: %w", err)
		}
	}
	protected := make(map[string]struct{}, len(p.Protected))
	for _, item := range p.Protected {
		protected[item.Path] = struct{}{}
	}
	maxSize := int64(DefaultMaxFileSizeBytes)
	if p.Safety != nil {
		// Safety tree itself was built with the plan's max size; the manifest
		// already marks every oversized path, so the default is only a fallback.
	}
	untrackedRaw, err := runGitBytes(ctx, p.RepoDir, nil, nil, "ls-files", "--others", "-z")
	if err != nil {
		return nil, fmt.Errorf("list remaining untracked files: %w", err)
	}
	absRepo, err := filepath.Abs(p.RepoDir)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, rel := range splitNullTerminated(untrackedRaw) {
		if _, ok := protected[rel]; ok {
			continue
		}
		if recoverable != nil {
			if _, ok := recoverable[rel]; !ok {
				continue
			}
		}
		if isExcludedSnapshotPath(rel, nil) {
			continue
		}
		fullPath := filepath.Join(absRepo, filepath.FromSlash(rel))
		if exceedsSnapshotSize(fullPath, maxSize) {
			continue
		}
		if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
			return removed, fmt.Errorf("remove untracked file %q: %w", rel, err)
		}
		removed = append(removed, rel)
		pruneEmptyParentDirs(filepath.Dir(fullPath), absRepo)
	}
	return removed, nil
}

// RollbackRestore restores the exact pre-restore checkout, index, refs and HEAD
// captured in RollbackInput and verifies the result before returning nil.
func RollbackRestore(ctx context.Context, in RollbackInput) error {
	if strings.TrimSpace(in.RepoDir) == "" {
		return errors.New("repoDir is required")
	}
	if err := CheckWorktreeIdentity(ctx, in.RepoDir, in.Identity); err != nil {
		return err
	}
	if strings.TrimSpace(in.SafetyTreeSHA) == "" {
		return errors.New("rollback requires a safety snapshot tree")
	}
	if _, err := runGit(ctx, in.RepoDir, nil, nil, "read-tree", "--reset", "-u", in.SafetyTreeSHA); err != nil {
		return fmt.Errorf("rollback read-tree safety tree: %w", err)
	}
	backedUp := make(map[string]struct{}, len(in.ProtectedBackups))
	for _, backup := range in.ProtectedBackups {
		full := filepath.Join(in.RepoDir, filepath.FromSlash(backup.Path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("rollback create protected dir %q: %w", backup.Path, err)
		}
		if err := os.WriteFile(full, backup.Data, backup.Mode); err != nil {
			return fmt.Errorf("rollback write protected file %q: %w", backup.Path, err)
		}
		if err := os.Chmod(full, backup.Mode); err != nil {
			return fmt.Errorf("rollback chmod protected file %q: %w", backup.Path, err)
		}
		backedUp[backup.Path] = struct{}{}
	}
	// Tracked protected files that exceeded the in-memory backup cap are
	// recreated from the blob validated during preflight collision checks.
	for _, item := range in.Protected {
		if _, ok := backedUp[item.Path]; ok {
			continue
		}
		if !item.Tracked {
			continue
		}
		blobSHA := strings.TrimSpace(item.BlobSHA)
		if blobSHA == "" {
			continue
		}
		if err := writeProtectedFromGitBlob(ctx, in.RepoDir, item.Path, blobSHA, os.FileMode(item.Mode)); err != nil {
			return err
		}
		backedUp[item.Path] = struct{}{}
	}
	indexPath, err := gitPath(ctx, in.RepoDir, "index")
	if err != nil {
		return err
	}
	if in.Original.IndexExists {
		if err := writeFileAtomic(indexPath, in.IndexData, 0o644); err != nil {
			return fmt.Errorf("rollback restore index: %w", err)
		}
	} else if err := os.Remove(indexPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("rollback remove index: %w", err)
	}
	for _, ref := range in.Original.Refs {
		if strings.TrimSpace(ref.SHA) == "" {
			if _, err := runGit(ctx, in.RepoDir, nil, nil, "update-ref", "-d", ref.RefName); err != nil && refExists(ctx, in.RepoDir, ref.RefName) {
				return fmt.Errorf("rollback delete ref %s: %w", ref.RefName, err)
			}
			continue
		}
		if _, err := runGit(ctx, in.RepoDir, nil, nil, "update-ref", ref.RefName, ref.SHA); err != nil {
			return fmt.Errorf("rollback restore ref %s: %w", ref.RefName, err)
		}
	}
	switch {
	case in.Original.HeadDetached:
		if in.Original.HeadSHA != "" {
			if _, err := runGit(ctx, in.RepoDir, nil, nil, "update-ref", "--no-deref", "HEAD", in.Original.HeadSHA); err != nil {
				return fmt.Errorf("rollback restore detached HEAD: %w", err)
			}
		} else {
			if _, err := runGit(ctx, in.RepoDir, nil, nil, "update-ref", "--no-deref", "-d", "HEAD"); err != nil {
				return fmt.Errorf("rollback clear detached HEAD: %w", err)
			}
		}
	case in.Original.HeadRef != "":
		if _, err := runGit(ctx, in.RepoDir, nil, nil, "symbolic-ref", "HEAD", in.Original.HeadRef); err != nil {
			return fmt.Errorf("rollback restore HEAD symbolic ref: %w", err)
		}
	default:
		return errors.New("rollback original HEAD state is incomplete")
	}
	if err := verifyRollback(ctx, in); err != nil {
		return fmt.Errorf("rollback verification failed: %w", err)
	}
	return nil
}

func verifyRollback(ctx context.Context, in RollbackInput) error {
	if err := CheckWorktreeIdentity(ctx, in.RepoDir, in.Identity); err != nil {
		return err
	}
	if in.Original.HeadDetached {
		if out, err := runGit(ctx, in.RepoDir, nil, nil, "symbolic-ref", "-q", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
			return fmt.Errorf("HEAD is symbolic (%s), expected detached", strings.TrimSpace(out))
		}
		if in.Original.HeadSHA != "" {
			if out, err := runGit(ctx, in.RepoDir, nil, nil, "rev-parse", "--verify", "HEAD"); err != nil || strings.TrimSpace(out) != in.Original.HeadSHA {
				return fmt.Errorf("HEAD = %q, expected detached %s", strings.TrimSpace(out), in.Original.HeadSHA)
			}
		}
	} else {
		out, err := runGit(ctx, in.RepoDir, nil, nil, "symbolic-ref", "-q", "HEAD")
		if err != nil || strings.TrimSpace(out) != in.Original.HeadRef {
			return fmt.Errorf("HEAD symbolic ref = %q, expected %s", strings.TrimSpace(out), in.Original.HeadRef)
		}
		if in.Original.HeadSHA != "" {
			if head, err := runGit(ctx, in.RepoDir, nil, nil, "rev-parse", "--verify", "HEAD"); err != nil || strings.TrimSpace(head) != in.Original.HeadSHA {
				return fmt.Errorf("HEAD SHA = %q, expected %s", strings.TrimSpace(head), in.Original.HeadSHA)
			}
		}
	}
	for _, ref := range in.Original.Refs {
		cur, err := runGit(ctx, in.RepoDir, nil, nil, "rev-parse", "--verify", "--quiet", ref.RefName)
		got := strings.TrimSpace(cur)
		if ref.SHA == "" {
			if err == nil && got != "" {
				return fmt.Errorf("ref %s exists at %s, expected absent", ref.RefName, got)
			}
			continue
		}
		if err != nil || got != ref.SHA {
			return fmt.Errorf("ref %s = %q, expected %s", ref.RefName, got, ref.SHA)
		}
	}
	if in.Original.IndexTreeSHA != "" {
		out, err := runGit(ctx, in.RepoDir, nil, nil, "write-tree")
		if err != nil || strings.TrimSpace(out) != in.Original.IndexTreeSHA {
			return fmt.Errorf("index tree = %q, expected %s (err=%v)", strings.TrimSpace(out), in.Original.IndexTreeSHA, err)
		}
	}
	indexPath, err := gitPath(ctx, in.RepoDir, "index")
	if err != nil {
		return err
	}
	if in.Original.IndexExists {
		data, err := os.ReadFile(indexPath)
		if err != nil {
			return fmt.Errorf("read restored index: %w", err)
		}
		sum := sha256.Sum256(data)
		if in.Original.IndexSHA256 != "" && hex.EncodeToString(sum[:]) != in.Original.IndexSHA256 {
			return fmt.Errorf("index bytes changed during rollback")
		}
	} else if _, err := os.Stat(indexPath); !os.IsNotExist(err) {
		return errors.New("index exists after rollback, expected absent")
	}
	if err := verifyTreeMatchesWorktree(ctx, in.RepoDir, in.SafetyTreeSHA); err != nil {
		return err
	}
	for _, item := range in.Protected {
		full := filepath.Join(in.RepoDir, filepath.FromSlash(item.Path))
		info, err := os.Lstat(full)
		if err != nil {
			return fmt.Errorf("protected path %q missing after rollback: %w", item.Path, err)
		}
		if info.Mode().IsRegular() && info.Size() != item.Size {
			return fmt.Errorf("protected path %q size changed during rollback: got %d want %d", item.Path, info.Size(), item.Size)
		}
		if item.SHA256 != "" {
			got, err := sha256FileStreaming(ctx, full)
			if err != nil {
				return fmt.Errorf("read protected path %q: %w", item.Path, err)
			}
			if got != item.SHA256 {
				return fmt.Errorf("protected path %q content changed during rollback", item.Path)
			}
		}
	}
	return nil
}

func verifyTreeMatchesWorktree(ctx context.Context, repoDir, treeSHA string) error {
	entries, err := treeEntries(ctx, repoDir, treeSHA)
	if err != nil {
		return fmt.Errorf("list tree %s for verification: %w", treeSHA, err)
	}
	paths := make([]string, 0, len(entries))
	for rel := range entries {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	for _, rel := range paths {
		entry := entries[rel]
		if entry.Type != "blob" {
			continue
		}
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if entry.Mode == "120000" {
			link, err := os.Readlink(full)
			if err != nil {
				return fmt.Errorf("worktree symlink %q missing after rollback: %w", rel, err)
			}
			want, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-p", entry.SHA)
			if err != nil {
				return fmt.Errorf("read tree symlink %q: %w", rel, err)
			}
			if link != want {
				return fmt.Errorf("worktree symlink %q = %q, expected %q", rel, link, want)
			}
			continue
		}
		info, err := os.Lstat(full)
		if err != nil {
			return fmt.Errorf("worktree file %q missing after rollback: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("worktree path %q is not a regular file", rel)
		}
		got, err := runGit(ctx, repoDir, nil, nil, "hash-object", "--", rel)
		if err != nil {
			return fmt.Errorf("hash worktree file %q: %w", rel, err)
		}
		if strings.TrimSpace(got) != entry.SHA {
			return fmt.Errorf("worktree file %q content differs from safety snapshot", rel)
		}
	}
	return nil
}

// RestoreSnapshot is the convenience prepare/apply/rollback entry point used by
// callers that do not need to persist intermediate stages.
func RestoreSnapshot(ctx context.Context, repoDir string, opts RestoreOptions) (*RestoreResult, error) {
	plan, err := PrepareRestore(ctx, repoDir, opts)
	if err != nil {
		return nil, err
	}
	if opts.OnStage != nil {
		opts.OnStage("safety_snapshot")
	}
	res, err := plan.Apply(ctx, RestoreHooks{
		BeforeStage: func(stage string) error {
			if opts.OnStage != nil {
				opts.OnStage(stage)
			}
			return nil
		},
		Fault: opts.Fault,
	})
	if err != nil {
		if plan.Safety != nil {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			rbErr := RollbackRestore(rollbackCtx, plan.RollbackInput())
			cancel()
			if rbErr != nil {
				return res, fmt.Errorf("%w; rollback failed: %v", err, rbErr)
			}
		}
		return res, err
	}
	return res, nil
}

// VerifyCheckoutState checks that the worktree is currently at the exact
// checkpoint target (HEAD form/SHA, index tree and tracked working files).
func VerifyCheckoutState(ctx context.Context, repoDir string, target RestoreTarget) error {
	if strings.TrimSpace(repoDir) == "" {
		return fmt.Errorf("%w: repoDir is required", ErrCheckoutDiverged)
	}
	if strings.TrimSpace(target.TreeSHA) == "" {
		return fmt.Errorf("%w: target tree is required", ErrCheckoutDiverged)
	}
	objType, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-t", target.TreeSHA)
	if err != nil || strings.TrimSpace(objType) != "tree" {
		return fmt.Errorf("%w: target tree %s unavailable", ErrCheckoutDiverged, target.TreeSHA)
	}
	if target.HeadDetached {
		if out, err := runGit(ctx, repoDir, nil, nil, "symbolic-ref", "-q", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
			return fmt.Errorf("%w: HEAD is on branch %s, expected detached", ErrCheckoutDiverged, strings.TrimSpace(out))
		}
	} else if branch := strings.TrimSpace(target.BranchName); branch != "" {
		out, err := runGit(ctx, repoDir, nil, nil, "symbolic-ref", "--short", "-q", "HEAD")
		if err != nil || strings.TrimSpace(out) != branch {
			return fmt.Errorf("%w: branch = %q, expected %s", ErrCheckoutDiverged, strings.TrimSpace(out), branch)
		}
	}
	if target.HeadSHA != "" {
		head, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "HEAD")
		if err != nil || strings.TrimSpace(head) != target.HeadSHA {
			return fmt.Errorf("%w: HEAD = %q, expected %s", ErrCheckoutDiverged, strings.TrimSpace(head), target.HeadSHA)
		}
	}
	indexTree, err := runGit(ctx, repoDir, nil, nil, "write-tree")
	if err != nil || strings.TrimSpace(indexTree) != target.TreeSHA {
		return fmt.Errorf("%w: index tree = %q, expected %s (err=%v)", ErrCheckoutDiverged, strings.TrimSpace(indexTree), target.TreeSHA, err)
	}
	if _, err := runGit(ctx, repoDir, nil, nil, "diff", "--quiet", target.TreeSHA, "--"); err != nil {
		return fmt.Errorf("%w: working tree differs from target tree %s", ErrCheckoutDiverged, target.TreeSHA)
	}
	return nil
}

func gitPath(ctx context.Context, repoDir, name string) (string, error) {
	out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--git-path", name)
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-path %s: %w", name, err)
	}
	p := strings.TrimSpace(out)
	if p == "" {
		return "", fmt.Errorf("git rev-parse --git-path %s returned empty", name)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(repoDir, p)
	}
	return p, nil
}

func refExists(ctx context.Context, repoDir, ref string) bool {
	out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "--quiet", ref)
	return err == nil && strings.TrimSpace(out) != ""
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".git-index-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	if err := tmp.Chmod(mode); err != nil {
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
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func gitPathExists(ctx context.Context, repoDir, gitRel string) bool {
	out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--git-path", gitRel)
	if err != nil {
		return false
	}
	p := strings.TrimSpace(out)
	if p == "" {
		return false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(repoDir, p)
	}
	_, statErr := os.Stat(p)
	return statErr == nil
}

func exceedsSnapshotSize(fullPath string, maxSize int64) bool {
	info, err := os.Lstat(fullPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return info.Size() > maxSize
}

func pruneEmptyParentDirs(dir, stopAt string) {
	for dir != stopAt && strings.HasPrefix(dir, stopAt+string(filepath.Separator)) {
		if filepath.Base(dir) == ".git" {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
