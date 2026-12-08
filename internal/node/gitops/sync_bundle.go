package gitops

import (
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
)

// ErrNoSyncChanges indicates there is nothing to send.
var ErrNoSyncChanges = errors.New("gitops: no unpushed commits or working-tree changes")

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
		if out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", opts.BaseRef); err == nil {
			base = strings.TrimSpace(out)
		}
	}

	unpushed := false
	if base != "" {
		if out, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--count", base+"..HEAD"); err == nil {
			if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
				unpushed = n > 0
			}
		}
	} else if out, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--count", "@{upstream}..HEAD"); err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
			unpushed = n > 0
		}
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

	var diffArgs []string
	if base != "" {
		diffArgs = []string{"diff", "--binary", "--no-color", base}
	} else {
		diffArgs = []string{"diff", "--binary", "--no-color", "HEAD"}
	}
	raw, err := runGitBytes(ctx, repoDir, nil, nil, diffArgs...)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, ErrNoSyncChanges
	}
	path := filepath.Join(outDir, "delegation-"+safeFilename(suffix)+".patch")
	if err := os.WriteFile(path, normalizePatchBytes(raw), 0o600); err != nil {
		return nil, fmt.Errorf("gitops: write patch: %w", err)
	}
	return finalizeArtifact(path, KindGitPatch, base, head, false)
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
