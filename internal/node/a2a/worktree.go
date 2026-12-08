package a2a

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WorktreeOptions describes a cold-start bare repo + isolated worktree.
type WorktreeOptions struct {
	// Root is the node-local directory that holds bare repos and worktrees.
	Root string
	// DelegationID scopes the worktree directory (idempotent cold start).
	DelegationID string
	// RepoURL is the git remote (file path or https/ssh URL). Optional when a
	// bare repo already exists and BaseCommitSHA is available.
	RepoURL string
	// BaseRef is the branch/ref to check out (default "HEAD").
	BaseRef string
	// BaseCommitSHA pins the worktree to a specific commit when available.
	BaseCommitSHA string
	// GitToken is injected in-memory for private remotes; never written to disk.
	GitToken string
}

// Worktree is a cold-started isolated checkout.
type Worktree struct {
	Dir       string
	BareDir   string
	BaseSHA   string
	CreatedAt time.Time
}

// EnsureWorktree cold-starts a bare repository and a detached isolated worktree.
// It is idempotent: an existing worktree is reused.
func EnsureWorktree(ctx context.Context, opts WorktreeOptions) (*Worktree, error) {
	if strings.TrimSpace(opts.Root) == "" {
		return nil, errors.New("a2a: worktree root is required")
	}
	if strings.TrimSpace(opts.DelegationID) == "" {
		return nil, errors.New("a2a: delegation id is required")
	}
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return nil, err
	}
	bareDir := filepath.Join(root, "bare", repoKey(opts.RepoURL))
	wtDir := filepath.Join(root, "worktrees", safeSegment(opts.DelegationID))

	authEnv := gitAuthEnv(opts.GitToken)

	if _, statErr := os.Stat(filepath.Join(bareDir, "HEAD")); statErr != nil {
		if err := os.MkdirAll(bareDir, 0o700); err != nil {
			return nil, fmt.Errorf("a2a: create bare dir: %w", err)
		}
		if _, err := runGit(ctx, root, authEnv, "init", "--bare", "--quiet", bareDir); err != nil {
			return nil, err
		}
	}
	if repoURL := strings.TrimSpace(opts.RepoURL); repoURL != "" {
		// set-url is idempotent whether or not origin exists.
		if _, err := runGit(ctx, root, authEnv, "--git-dir", bareDir, "remote", "add", "origin", repoURL); err != nil {
			if _, err := runGit(ctx, root, authEnv, "--git-dir", bareDir, "remote", "set-url", "origin", repoURL); err != nil {
				return nil, err
			}
		}
		if _, err := runGit(ctx, root, authEnv, "--git-dir", bareDir, "fetch", "--quiet", "--force", "--prune", "origin",
			"+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return nil, err
		}
	}

	rev := resolveBaseRev(ctx, root, bareDir, opts)

	if _, statErr := os.Stat(filepath.Join(wtDir, ".git")); statErr != nil {
		if err := os.MkdirAll(filepath.Dir(wtDir), 0o700); err != nil {
			return nil, fmt.Errorf("a2a: create worktree parent: %w", err)
		}
		if _, err := runGit(ctx, root, nil, "--git-dir", bareDir, "worktree", "add", "--detach", "--quiet", wtDir, rev); err != nil {
			return nil, err
		}
	}

	head, err := runGit(ctx, wtDir, nil, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	return &Worktree{
		Dir:       wtDir,
		BareDir:   bareDir,
		BaseSHA:   strings.TrimSpace(head),
		CreatedAt: time.Now().UTC(),
	}, nil
}

func resolveBaseRev(ctx context.Context, dir, bareDir string, opts WorktreeOptions) string {
	if sha := strings.TrimSpace(opts.BaseCommitSHA); sha != "" {
		if _, err := runGit(ctx, dir, nil, "--git-dir", bareDir, "cat-file", "-e", sha+"^{commit}"); err == nil {
			return sha
		}
	}
	ref := strings.TrimSpace(opts.BaseRef)
	switch {
	case ref == "" || ref == "HEAD":
		if _, err := runGit(ctx, dir, nil, "--git-dir", bareDir, "rev-parse", "--verify", "FETCH_HEAD"); err == nil {
			return "FETCH_HEAD"
		}
		if _, err := runGit(ctx, dir, nil, "--git-dir", bareDir, "rev-parse", "--verify", "refs/remotes/origin/HEAD"); err == nil {
			return "refs/remotes/origin/HEAD"
		}
		return "HEAD"
	case strings.HasPrefix(ref, "refs/"):
		return ref
	default:
		if _, err := runGit(ctx, dir, nil, "--git-dir", bareDir, "rev-parse", "--verify", "refs/remotes/origin/"+ref); err == nil {
			return "refs/remotes/origin/" + ref
		}
		return ref
	}
}

// gitAuthEnv injects credentials through process environment only. The token is
// never written to disk; GIT_ASKPASS is intentionally empty and prompting is
// disabled, while an inline credential helper echoes the env token.
func gitAuthEnv(token string) []string {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		TicketEnvToken + "=" + token,
	}
	helper := `!f() { test "$1" = get && { echo "username=agent-mesh"; echo "password=${` + TicketEnvToken + `}"; }; }; f`
	return append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0="+helper)
}

func repoKey(repoURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(repoURL)))
	return hex.EncodeToString(sum[:8])
}

func safeSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "delegation"
	}
	return b.String()
}

func runGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(append([]string{}, os.Environ()...), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("a2a: git %s: %w (stderr: %s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
