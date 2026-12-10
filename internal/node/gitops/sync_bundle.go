package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Sync artifact kinds mirror the attachments.kind CHECK constraint.
const (
	KindGitBundle = "git_bundle"
	KindGitPatch  = "git_patch"

	// emptyTreeSHA is git's well-known empty tree object.
	emptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var (
	// ErrNoSyncChanges indicates there is nothing to send.
	ErrNoSyncChanges = errors.New("gitops: no unpushed commits or working-tree changes")
	// ErrDirtyWorktree indicates a bundle would silently drop uncommitted or untracked changes.
	// Commit or stash them first, or send only working-tree changes (no unpushed commits).
	ErrDirtyWorktree = errors.New("gitops: working tree has uncommitted changes")
)

// SyncArtifact is a packed outbound git bundle or binary patch.
type SyncArtifact struct {
	Path          string            `json:"path"`
	Filename      string            `json:"filename"`
	Kind          string            `json:"kind"`
	SizeBytes     int64             `json:"size_bytes"`
	SHA256        string            `json:"sha256"`
	BaseCommitSHA string            `json:"base_commit_sha,omitempty"`
	HeadCommitSHA string            `json:"head_commit_sha,omitempty"`
	HasUnpushed   bool              `json:"has_unpushed"`
	CreatedAt     time.Time         `json:"created_at"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// OutboundOptions configures PackOutbound.
type OutboundOptions struct {
	// BaseCommitSHA is the common ancestor. When it has commits ahead, a git
	// bundle is produced; otherwise a binary diff is produced.
	BaseCommitSHA string
	// BaseRef is used when BaseCommitSHA is empty (default: upstream/HEAD).
	BaseRef string
	// OutputDir receives the temp artifact (default os.TempDir()).
	OutputDir string
	// DelegationID is used to build a stable filename.
	DelegationID string
}

// PackOutbound packs unpushed commits as a git bundle, or falls back to a
// binary git patch when only working-tree changes exist.
func PackOutbound(ctx context.Context, repoDir string, opts OutboundOptions) (*SyncArtifact, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("gitops: repoDir is required")
	}
	headOut, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("gitops: resolve HEAD: %w", err)
	}
	head := strings.TrimSpace(headOut)

	base := strings.TrimSpace(opts.BaseCommitSHA)
	if base != "" {
		if _, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-e", base+"^{commit}"); err != nil {
			base = ""
		}
	}
	if base == "" && strings.TrimSpace(opts.BaseRef) != "" {
		if out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "--quiet", strings.TrimSpace(opts.BaseRef)); err == nil {
			base = strings.TrimSpace(out)
		}
	}
	if base == "" {
		// Resolve the configured upstream to a concrete commit. The merge-base is the common
		// ancestor a receiving repository can actually fast-forward from, even when the local
		// branch is behind its remote.
		if upstream, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "--quiet", "@{upstream}"); err == nil {
			upstream = strings.TrimSpace(upstream)
			if mergeBase, mbErr := runGit(ctx, repoDir, nil, nil, "merge-base", "HEAD", upstream); mbErr == nil {
				base = strings.TrimSpace(mergeBase)
			} else {
				base = upstream
			}
		}
	}

	unpushed := false
	if base != "" {
		if out, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--count", base+"..HEAD"); err == nil {
			if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
				unpushed = n > 0
			}
		}
	}

	dirty, err := worktreeDirty(ctx, repoDir)
	if err != nil {
		return nil, err
	}

	outDir := strings.TrimSpace(opts.OutputDir)
	if outDir == "" {
		outDir = os.TempDir()
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, fmt.Errorf("gitops: create output dir: %w", err)
	}
	suffix := strings.TrimSpace(opts.DelegationID)
	if suffix == "" {
		suffix = head[:12]
	}

	if unpushed {
		// A bundle carries commits only. Refuse rather than silently dropping uncommitted or
		// untracked files that the delegate may consider part of its result.
		if dirty {
			return nil, fmt.Errorf("%w: %s has unpushed commits plus uncommitted changes; commit or stash them before packing", ErrDirtyWorktree, repoDir)
		}
		path := filepath.Join(outDir, "delegation-"+safeFilename(suffix)+".bundle")
		_ = os.Remove(path)
		if _, err := runGit(ctx, repoDir, nil, nil, "bundle", "create", path, base+"..HEAD"); err != nil {
			return nil, err
		}
		art, err := finalizeArtifact(path, KindGitBundle, base, head, true)
		if err != nil {
			return nil, err
		}
		return art, nil
	}

	raw, err := packWorktreePatch(ctx, repoDir, head)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, ErrNoSyncChanges
	}
	path := filepath.Join(outDir, "delegation-"+safeFilename(suffix)+".patch")
	if err := os.WriteFile(path, normalizeOutboundPatch(raw), 0o600); err != nil {
		return nil, fmt.Errorf("gitops: write patch: %w", err)
	}
	return finalizeArtifact(path, KindGitPatch, base, head, false)
}

// worktreeDirty reports whether the (non-ignored) working tree differs from HEAD.
func worktreeDirty(ctx context.Context, repoDir string) (bool, error) {
	raw, err := runGitBytes(ctx, repoDir, nil, nil, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	if err != nil {
		return false, fmt.Errorf("gitops: inspect working tree: %w", err)
	}
	return len(raw) > 0, nil
}

// packWorktreePatch produces a binary diff from HEAD to the full working tree, including
// non-ignored untracked files. It builds the tree in an isolated temporary index so the
// repository's real index is never mutated.
func packWorktreePatch(ctx context.Context, repoDir, head string) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "agent-mesh-pack-*")
	if err != nil {
		return nil, fmt.Errorf("gitops: create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	idxEnv := []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, "index")}
	baseTree := head
	if strings.TrimSpace(head) != "" {
		if _, err := runGit(ctx, repoDir, idxEnv, nil, "read-tree", "HEAD"); err != nil {
			return nil, fmt.Errorf("gitops: read-tree HEAD for outbound pack: %w", err)
		}
	} else {
		baseTree = emptyTreeSHA
	}
	if _, err := runGit(ctx, repoDir, idxEnv, nil, "add", "-A", "--", "."); err != nil {
		return nil, fmt.Errorf("gitops: stage working tree for outbound pack: %w", err)
	}
	raw, err := runGitBytes(ctx, repoDir, idxEnv, nil, "diff", "--binary", "--no-color", "--cached", baseTree)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// normalizeOutboundPatch normalizes CRLF line endings only for text patches. Rewriting a
// binary patch corrupts its literal/delta payload, so it must be written byte-for-byte.
func normalizeOutboundPatch(data []byte) []byte {
	if bytes.Contains(data, []byte("GIT binary patch")) {
		return data
	}
	return normalizePatchBytes(data)
}

func finalizeArtifact(path, kind, base, head string, unpushed bool) (*SyncArtifact, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	meta := map[string]string{"kind": kind}
	if base != "" {
		meta["base_commit_sha"] = base
	}
	return &SyncArtifact{
		Path:          path,
		Filename:      filepath.Base(path),
		Kind:          kind,
		SizeBytes:     size,
		SHA256:        hex.EncodeToString(h.Sum(nil)),
		BaseCommitSHA: base,
		HeadCommitSHA: head,
		HasUnpushed:   unpushed,
		CreatedAt:     time.Now().UTC(),
		Metadata:      meta,
	}, nil
}

func safeFilename(s string) string {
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
		return "sync"
	}
	return b.String()
}
