package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

type inferredWorktree struct {
	Path          string
	Name          string
	Branch        string
	BaseBranch    string
	BaseCommitSHA string
}

func runGitReadOnly(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)), err
	}
	return strings.TrimSpace(string(out)), nil
}

func canonicalExistingPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func gitWorktreeRoot(path string) (string, error) {
	out, err := runGitReadOnly(path, "rev-parse", "--show-toplevel")
	if err != nil {
		if out != "" {
			return "", fmt.Errorf("not a Git worktree: %s (%v)", out, err)
		}
		return "", fmt.Errorf("not a Git worktree: %v", err)
	}
	if out == "" {
		return "", errors.New("not a Git worktree: empty root")
	}
	return canonicalExistingPath(out)
}

func setupWorktreeName(path string) string {
	name := filepath.Base(filepath.Clean(path))
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "worktree"
	}
	const maxLen = 128
	if len(name) > maxLen {
		cut := 0
		for i := range name {
			if i > maxLen {
				break
			}
			cut = i
		}
		name = name[:cut]
		for name != "" && !utf8.ValidString(name) {
			name = name[:len(name)-1]
		}
	}
	if name == "" {
		name = "worktree"
	}
	return name
}

func deriveWorktreeBranch(path string) string {
	if out, err := runGitReadOnly(path, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	if out, err := runGitReadOnly(path, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	return "HEAD"
}

func deriveBaseBranch(path, override, currentBranch string) string {
	if v := strings.TrimSpace(override); v != "" {
		return v
	}
	if out, err := runGitReadOnly(path, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		out = strings.TrimSpace(out)
		if rest, ok := strings.CutPrefix(out, "origin/"); ok && rest != "" {
			return rest
		}
		if out != "" {
			return out
		}
	}
	for _, candidate := range []string{"main", "master"} {
		if _, err := runGitReadOnly(path, "show-ref", "--verify", "--quiet", "refs/heads/"+candidate); err == nil {
			return candidate
		}
	}
	if currentBranch != "" {
		return currentBranch
	}
	return "main"
}

// inferWorktrees resolves the worktree list without modifying or checking out
// any files. With no explicit paths it auto-detects the current directory's
// Git root.
func inferWorktrees(paths []string, cwd string, baseBranchOverride string) ([]inferredWorktree, error) {
	candidates := make([]string, 0, len(paths))
	if len(paths) == 0 {
		if strings.TrimSpace(cwd) == "" {
			var err error
			cwd, err = os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("determine current directory: %w", err)
			}
		}
		root, err := gitWorktreeRoot(cwd)
		if err != nil {
			return nil, fmt.Errorf("not inside a Git repository (%v); pass --worktree PATH (repeatable) or --no-worktree", err)
		}
		candidates = append(candidates, root)
	} else {
		for _, raw := range paths {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return nil, errors.New("--worktree path must not be empty")
			}
			canonical, err := canonicalExistingPath(raw)
			if err != nil {
				return nil, fmt.Errorf("worktree path %q: %w", raw, err)
			}
			info, err := os.Stat(canonical)
			if err != nil {
				return nil, fmt.Errorf("worktree path %q: %w", raw, err)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("worktree path %q is not a directory", raw)
			}
			root, err := gitWorktreeRoot(canonical)
			if err != nil {
				return nil, fmt.Errorf("worktree path %q is not inside a Git worktree: %w", raw, err)
			}
			if root != canonical {
				return nil, fmt.Errorf("worktree path %q is not a Git worktree root (Git root is %s)", canonical, root)
			}
			candidates = append(candidates, canonical)
		}
	}

	seen := make(map[string]struct{}, len(candidates))
	out := make([]inferredWorktree, 0, len(candidates))
	for _, path := range candidates {
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		head, err := runGitReadOnly(path, "rev-parse", "HEAD")
		if err != nil || strings.TrimSpace(head) == "" {
			if head != "" {
				return nil, fmt.Errorf("worktree %q has no HEAD commit: %s (%v)", path, head, err)
			}
			return nil, fmt.Errorf("worktree %q has no HEAD commit: %v", path, err)
		}
		branch := deriveWorktreeBranch(path)
		out = append(out, inferredWorktree{
			Path:          path,
			Name:          setupWorktreeName(path),
			Branch:        branch,
			BaseBranch:    deriveBaseBranch(path, baseBranchOverride, branch),
			BaseCommitSHA: strings.TrimSpace(head),
		})
	}
	return out, nil
}

func registerSetupWorktrees(
	ctx context.Context,
	client hubv1connect.HubControlServiceClient,
	workspaceID string,
	worktrees []inferredWorktree,
) ([]ConfigWorktree, error) {
	out := make([]ConfigWorktree, 0, len(worktrees))
	for i, wt := range worktrees {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		resp, err := client.RegisterWorktree(callCtx, connect.NewRequest(&hubv1.RegisterWorktreeRequest{
			Name:           wt.Name,
			LocalPath:      wt.Path,
			BranchName:     wt.Branch,
			BaseBranch:     wt.BaseBranch,
			BaseCommitSha:  wt.BaseCommitSHA,
			IsMain:         i == 0,
			IdempotencyKey: "setup-worktree-" + uuid.NewString(),
		}))
		cancel()
		if err != nil {
			return nil, fmt.Errorf("register worktree %s: %w", wt.Path, err)
		}
		row := resp.Msg.GetWorktree()
		if row == nil || strings.TrimSpace(row.GetId()) == "" {
			return nil, fmt.Errorf("register worktree %s: Hub returned an empty worktree id", wt.Path)
		}
		if row.GetWorkspaceId() != "" && row.GetWorkspaceId() != workspaceID {
			return nil, fmt.Errorf("register worktree %s: Hub returned workspace %s, want %s", wt.Path, row.GetWorkspaceId(), workspaceID)
		}
		out = append(out, ConfigWorktree{
			ID:            row.GetId(),
			Path:          wt.Path,
			Name:          wt.Name,
			Branch:        wt.Branch,
			BaseBranch:    wt.BaseBranch,
			BaseCommitSHA: wt.BaseCommitSHA,
		})
	}
	return out, nil
}
