package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// RestoreOptions configures a non-destructive checkpoint restore.
type RestoreOptions struct {
	TargetTreeSHA      string
	TargetBranchName   string
	TargetHeadDetached bool
	TargetHeadSHA      string
	SafetyCheckpointID string
	SkipSafetySnapshot bool
	// MaxFileSizeBytes mirrors SnapshotOptions.MaxFileSizeBytes. Untracked files above this
	// limit are preserved during cleanup because they were excluded from the snapshot.
	MaxFileSizeBytes int64
	// OnStage, when set, is called at each restore milestone
	// (safety_snapshot, restoring_git, switching_branch) so a caller can publish
	// progress before the next destructive step begins.
	OnStage func(stage string)
}

// RestoreResult reports actions taken during RestoreSnapshot.
type RestoreResult struct {
	SafetySnapshot   *SnapshotResult
	AbortedMerge     bool
	AbortedRebase    bool
	RemovedUntracked []string
}

// ValidateWorktree checks that repoDir is an existing directory inside a Git
// working tree. The node-local restore endpoint calls it before touching disk.
func ValidateWorktree(ctx context.Context, repoDir string) error {
	if strings.TrimSpace(repoDir) == "" {
		return errors.New("worktree dir is required")
	}
	info, err := os.Stat(repoDir)
	if err != nil {
		return fmt.Errorf("worktree dir %q: %w", repoDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree dir %q is not a directory", repoDir)
	}
	out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return fmt.Errorf("worktree dir %q is not a git worktree: %w", repoDir, err)
	}
	if strings.TrimSpace(out) != "true" {
		return fmt.Errorf("worktree dir %q is not a git worktree", repoDir)
	}
	return nil
}

// RestoreSnapshot safely restores repoDir to TargetTreeSHA by:
//  1. Creating a safety snapshot before modifying the worktree (unless SkipSafetySnapshot).
//  2. Aborting any in-progress merge, rebase, or cherry-pick.
//  3. Running git read-tree --reset -u <TargetTreeSHA> and removing ONLY newly
//     added non-ignored untracked files (preserving .gitignored dirs such as
//     node_modules, .env, target).
//  4. Restoring branch/HEAD state to the checkpoint's branch or detached head.
//
// Each milestone is reported through RestoreOptions.OnStage. On a failure after
// the safety snapshot the partial *RestoreResult is returned alongside the
// error so the caller can persist the snapshot and roll back.
func RestoreSnapshot(ctx context.Context, repoDir string, opts RestoreOptions) (*RestoreResult, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("repoDir is required")
	}
	if strings.TrimSpace(opts.TargetTreeSHA) == "" {
		return nil, errors.New("TargetTreeSHA is required")
	}
	if err := ValidateWorktree(ctx, repoDir); err != nil {
		return nil, err
	}
	emitStage := func(stage string) {
		if opts.OnStage != nil {
			opts.OnStage(stage)
		}
	}

	objType, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-t", opts.TargetTreeSHA)
	if err != nil {
		return nil, fmt.Errorf("verify TargetTreeSHA %q: %w", opts.TargetTreeSHA, err)
	}
	if strings.TrimSpace(objType) != "tree" {
		return nil, fmt.Errorf("TargetTreeSHA %q is %q, expected tree", opts.TargetTreeSHA, strings.TrimSpace(objType))
	}

	res := &RestoreResult{}

	// Step 1: Safety snapshot before destructive reset.
	if !opts.SkipSafetySnapshot {
		emitStage("safety_snapshot")
		safetyID := strings.TrimSpace(opts.SafetyCheckpointID)
		if safetyID == "" {
			safetyID = "safety-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		}
		safety, snapErr := CreateSnapshot(ctx, repoDir, SnapshotOptions{
			CheckpointID:     safetyID,
			AnchorRef:        true,
			MaxFileSizeBytes: opts.MaxFileSizeBytes,
		})
		if snapErr != nil {
			return nil, fmt.Errorf("create safety snapshot: %w", snapErr)
		}
		res.SafetySnapshot = safety
	}

	// Step 2: Abort in-progress merge / rebase / cherry-pick if present.
	emitStage("restoring_git")
	if gitPathExists(ctx, repoDir, "MERGE_HEAD") {
		if _, err := runGit(ctx, repoDir, nil, nil, "merge", "--abort"); err != nil {
			return res, fmt.Errorf("abort in-progress merge: %w", err)
		}
		res.AbortedMerge = true
	}
	if gitPathExists(ctx, repoDir, "rebase-merge") || gitPathExists(ctx, repoDir, "rebase-apply") {
		if _, err := runGit(ctx, repoDir, nil, nil, "rebase", "--abort"); err != nil {
			return res, fmt.Errorf("abort in-progress rebase: %w", err)
		}
		res.AbortedRebase = true
	}
	if gitPathExists(ctx, repoDir, "CHERRY_PICK_HEAD") {
		_, _ = runGit(ctx, repoDir, nil, nil, "cherry-pick", "--abort")
	}

	// Step 3: Reset index & tracked working-tree files to target tree.
	if _, err := runGit(ctx, repoDir, nil, nil, "read-tree", "--reset", "-u", opts.TargetTreeSHA); err != nil {
		return res, fmt.Errorf("git read-tree --reset -u %s: %w", opts.TargetTreeSHA, err)
	}

	// Remove ONLY newly added non-ignored untracked files that the snapshot did not
	// deliberately exclude. Paths matching the snapshot exclusions (*.pem, id_rsa, .env*,
	// oversized files) remain untracked after read-tree, but they are user data, not restore
	// residue, so they must survive.
	maxSize := opts.MaxFileSizeBytes
	if maxSize <= 0 {
		maxSize = DefaultMaxFileSizeBytes
	}
	untrackedRaw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return res, fmt.Errorf("list remaining untracked files: %w", err)
	}

	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return res, err
	}

	for _, rel := range splitNullTerminated(untrackedRaw) {
		fullPath := filepath.Join(absRepo, filepath.FromSlash(rel))
		if isExcludedSnapshotPath(rel, nil) || exceedsSnapshotSize(fullPath, maxSize) {
			continue
		}
		if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
			return res, fmt.Errorf("remove untracked file %q: %w", rel, err)
		}
		res.RemovedUntracked = append(res.RemovedUntracked, rel)
		pruneEmptyParentDirs(filepath.Dir(fullPath), absRepo)
	}

	// Step 4: Restore branch / HEAD pointer.
	emitStage("switching_branch")
	if opts.TargetHeadDetached {
		if opts.TargetHeadSHA != "" {
			if _, err := runGit(ctx, repoDir, nil, nil, "update-ref", "--no-deref", "HEAD", opts.TargetHeadSHA); err != nil {
				return res, fmt.Errorf("restore detached HEAD: %w", err)
			}
		}
	} else if strings.TrimSpace(opts.TargetBranchName) != "" {
		ref := "refs/heads/" + opts.TargetBranchName
		if opts.TargetHeadSHA != "" {
			if _, err := runGit(ctx, repoDir, nil, nil, "update-ref", ref, opts.TargetHeadSHA); err != nil {
				return res, fmt.Errorf("restore branch ref %s: %w", ref, err)
			}
		}
		if _, err := runGit(ctx, repoDir, nil, nil, "symbolic-ref", "HEAD", ref); err != nil {
			return res, fmt.Errorf("restore symbolic-ref HEAD -> %s: %w", ref, err)
		}
	} else if opts.TargetHeadSHA != "" {
		if curRef, err := runGit(ctx, repoDir, nil, nil, "symbolic-ref", "-q", "HEAD"); err == nil && strings.TrimSpace(curRef) != "" {
			if _, uerr := runGit(ctx, repoDir, nil, nil, "update-ref", strings.TrimSpace(curRef), opts.TargetHeadSHA); uerr != nil {
				return res, fmt.Errorf("restore current branch ref: %w", uerr)
			}
		} else if _, uerr := runGit(ctx, repoDir, nil, nil, "update-ref", "--no-deref", "HEAD", opts.TargetHeadSHA); uerr != nil {
			return res, fmt.Errorf("restore HEAD ref: %w", uerr)
		}
	}

	return res, nil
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
