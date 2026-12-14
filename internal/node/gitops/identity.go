package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrWorktreeIdentityMismatch reports that a worktree path no longer resolves
// to the same canonical checkout/git-dir identity that was previously trusted.
var ErrWorktreeIdentityMismatch = errors.New("gitops: worktree identity mismatch")

// WorktreeIdentity uniquely identifies one local Git checkout well enough to
// detect replacement by a different repository, a moved directory, or a symlink
// swapped in at the same path. Dev/Ino are platform-specific and may be zero on
// platforms where the stat identity is unavailable; Root and GitDir still bind
// the canonical paths.
type WorktreeIdentity struct {
	Root      string `json:"root"`
	GitDir    string `json:"git_dir"`
	RootDev   uint64 `json:"root_dev,omitempty"`
	RootIno   uint64 `json:"root_ino,omitempty"`
	GitDirDev uint64 `json:"git_dir_dev,omitempty"`
	GitDirIno uint64 `json:"git_dir_ino,omitempty"`
}

// Same reports whether two identities describe the same checkout.
func (a WorktreeIdentity) Same(b WorktreeIdentity) bool {
	if a.Root == "" || b.Root == "" || a.Root != b.Root || a.GitDir != b.GitDir {
		return false
	}
	if a.RootDev != 0 && b.RootDev != 0 && a.RootDev != b.RootDev {
		return false
	}
	if a.RootIno != 0 && b.RootIno != 0 && a.RootIno != b.RootIno {
		return false
	}
	if a.GitDirDev != 0 && b.GitDirDev != 0 && a.GitDirDev != b.GitDirDev {
		return false
	}
	if a.GitDirIno != 0 && b.GitDirIno != 0 && a.GitDirIno != b.GitDirIno {
		return false
	}
	return true
}

// InspectWorktree validates that repoDir is the root of a Git working tree and
// returns its canonical root and git-dir identity. A symlink at repoDir itself
// is rejected so a persisted path cannot be redirected by replacing the final
// path component with a symlink.
func InspectWorktree(ctx context.Context, repoDir string) (WorktreeIdentity, error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" {
		return WorktreeIdentity{}, errors.New("worktree dir is required")
	}
	info, err := os.Lstat(repoDir)
	if err != nil {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q: %w", repoDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return WorktreeIdentity{}, fmt.Errorf("%w: worktree dir %q is a symlink", ErrWorktreeIdentityMismatch, repoDir)
	}
	if !info.IsDir() {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q is not a directory", repoDir)
	}
	root, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q: resolve: %w", repoDir, err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return WorktreeIdentity{}, err
	}

	out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q is not a git worktree: %w", repoDir, err)
	}
	if strings.TrimSpace(out) != "true" {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q is not a git worktree", repoDir)
	}
	topRaw, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q: rev-parse --show-toplevel: %w", repoDir, err)
	}
	top := strings.TrimSpace(topRaw)
	if top == "" {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q has no toplevel", repoDir)
	}
	topResolved, err := filepath.EvalSymlinks(top)
	if err != nil {
		return WorktreeIdentity{}, fmt.Errorf("worktree toplevel %q: resolve: %w", top, err)
	}
	topResolved, err = filepath.Abs(topResolved)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	if !samePath(root, topResolved) {
		return WorktreeIdentity{}, fmt.Errorf("worktree dir %q is not the checkout root (%q)", repoDir, topResolved)
	}

	gitDirRaw, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--absolute-git-dir")
	if err != nil || strings.TrimSpace(gitDirRaw) == "" {
		gitDirRaw, err = runGit(ctx, repoDir, nil, nil, "rev-parse", "--git-dir")
		if err != nil {
			return WorktreeIdentity{}, fmt.Errorf("worktree dir %q: rev-parse --git-dir: %w", repoDir, err)
		}
	}
	gitDir := strings.TrimSpace(gitDirRaw)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoDir, gitDir)
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		return WorktreeIdentity{}, fmt.Errorf("worktree git dir %q: resolve: %w", gitDir, err)
	}
	gitDir, err = filepath.Abs(gitDir)
	if err != nil {
		return WorktreeIdentity{}, err
	}

	rootDev, rootIno := statIdentity(root)
	gitDev, gitIno := statIdentity(gitDir)
	return WorktreeIdentity{
		Root:      root,
		GitDir:    gitDir,
		RootDev:   rootDev,
		RootIno:   rootIno,
		GitDirDev: gitDev,
		GitDirIno: gitIno,
	}, nil
}

// CheckWorktreeIdentity re-inspects repoDir and verifies it is still the same
// canonical checkout that was trusted earlier.
func CheckWorktreeIdentity(ctx context.Context, repoDir string, expected WorktreeIdentity) error {
	if strings.TrimSpace(expected.Root) == "" || strings.TrimSpace(expected.GitDir) == "" {
		return fmt.Errorf("%w: missing expected identity", ErrWorktreeIdentityMismatch)
	}
	current, err := InspectWorktree(ctx, repoDir)
	if err != nil {
		if errors.Is(err, ErrWorktreeIdentityMismatch) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrWorktreeIdentityMismatch, err)
	}
	if !current.Same(expected) {
		return fmt.Errorf("%w: expected root=%s gitdir=%s, found root=%s gitdir=%s",
			ErrWorktreeIdentityMismatch, expected.Root, expected.GitDir, current.Root, current.GitDir)
	}
	return nil
}

func samePath(a, b string) bool {
	if a == b {
		return true
	}
	return filepath.Clean(a) == filepath.Clean(b)
}
