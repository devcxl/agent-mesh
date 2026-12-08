package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Merge status values mirror agent_delegations.merge_status.
const (
	MergeStatusApplied  = "applied"
	MergeStatusConflict = "conflict"
)

var (
	// ErrCaseCollision indicates two paths differ only by case.
	ErrCaseCollision = errors.New("gitops: case-insensitive path collision")
	// ErrPatchConflict indicates `git apply --3way` could not apply cleanly.
	ErrPatchConflict = errors.New("gitops: patch does not apply cleanly")
)

// ApplyResult reports the outcome of ApplyIncomingPatch.
type ApplyResult struct {
	MergeStatus   string
	Applied       bool
	Files         []string
	ConflictFiles []string
	HeadCommitSHA string
}

// ApplyIncomingPatch normalizes LF and applies a patch with `git apply --3way`,
// refusing to overwrite on case collisions or conflicts.
func ApplyIncomingPatch(ctx context.Context, repoDir, patchPath string) (*ApplyResult, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("gitops: repoDir is required")
	}
	raw, err := os.ReadFile(patchPath)
	if err != nil {
		return nil, fmt.Errorf("gitops: read patch: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("gitops: patch is empty")
	}
	isBinary := bytes.Contains(raw, []byte("GIT binary patch"))
	data := raw
	if !isBinary {
		data = normalizePatchBytes(data)
	}

	incoming := extractPatchPaths(data)
	existing, err := listTrackedPaths(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	if err := DetectCaseCollision(incoming, existing); err != nil {
		return &ApplyResult{
			MergeStatus:   MergeStatusConflict,
			ConflictFiles: incoming,
		}, err
	}

	tmpDir, err := os.MkdirTemp("", "agent-mesh-apply-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	tmpPatch := filepath.Join(tmpDir, "incoming.patch")
	if err := os.WriteFile(tmpPatch, data, 0o600); err != nil {
		return nil, err
	}

	if _, err := runGit(ctx, repoDir, nil, nil, "apply", "--check", "--3way", "--whitespace=nowarn", tmpPatch); err != nil {
		return &ApplyResult{
			MergeStatus:   MergeStatusConflict,
			ConflictFiles: incoming,
		}, fmt.Errorf("%w: %v", ErrPatchConflict, err)
	}
	if _, err := runGit(ctx, repoDir, nil, nil, "apply", "--3way", "--whitespace=nowarn", tmpPatch); err != nil {
		return &ApplyResult{
			MergeStatus:   MergeStatusConflict,
			ConflictFiles: incoming,
		}, fmt.Errorf("%w: %v", ErrPatchConflict, err)
	}

	head := ""
	if out, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "HEAD"); err == nil {
		head = strings.TrimSpace(out)
	}
	return &ApplyResult{
		MergeStatus:   MergeStatusApplied,
		Applied:       true,
		Files:         incoming,
		HeadCommitSHA: head,
	}, nil
}

// DetectCaseCollision rejects incoming paths that collide case-insensitively
// with each other or with existing tracked paths (different original case).
func DetectCaseCollision(incoming, existing []string) error {
	seen := make(map[string]string, len(existing)+len(incoming))
	for _, p := range existing {
		clean := cleanPath(p)
		if clean == "" {
			continue
		}
		seen[strings.ToLower(clean)] = clean
	}
	local := make(map[string]string, len(incoming))
	for _, p := range incoming {
		clean := cleanPath(p)
		if clean == "" {
			continue
		}
		lower := strings.ToLower(clean)
		if prev, ok := seen[lower]; ok && prev != clean {
			return fmt.Errorf("%w: %q vs existing %q", ErrCaseCollision, clean, prev)
		}
		if prev, ok := local[lower]; ok && prev != clean {
			return fmt.Errorf("%w: %q vs incoming %q", ErrCaseCollision, clean, prev)
		}
		local[lower] = clean
		seen[lower] = clean
	}
	return nil
}

func cleanPath(p string) string {
	p = strings.TrimSpace(strings.Trim(p, `"`))
	p = strings.TrimPrefix(p, "./")
	if p == "" || p == "/dev/null" {
		return ""
	}
	return p
}

func normalizePatchBytes(data []byte) []byte {
	if !bytes.Contains(data, []byte("\r\n")) {
		return data
	}
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
}

// NormalizeLF is the exported LF normalizer used by return-artifact handling.
func NormalizeLF(data []byte) []byte { return normalizePatchBytes(data) }

func extractPatchPaths(data []byte) []string {
	set := make(map[string]struct{})
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			rest := strings.TrimPrefix(line, "diff --git ")
			a, b, ok := splitDiffGitPaths(rest)
			if ok {
				if p := cleanPath(strings.TrimPrefix(a, "a/")); p != "" {
					set[p] = struct{}{}
				}
				if p := cleanPath(strings.TrimPrefix(b, "b/")); p != "" {
					set[p] = struct{}{}
				}
			}
		case strings.HasPrefix(line, "+++ "):
			if p := cleanPath(strings.TrimPrefix(line, "+++ ")); p != "" {
				set[strings.TrimPrefix(p, "b/")] = struct{}{}
			}
		case strings.HasPrefix(line, "--- "):
			if p := cleanPath(strings.TrimPrefix(line, "--- ")); p != "" {
				set[strings.TrimPrefix(p, "a/")] = struct{}{}
			}
		case strings.HasPrefix(line, "rename to "):
			if p := cleanPath(strings.TrimPrefix(line, "rename to ")); p != "" {
				set[p] = struct{}{}
			}
		case strings.HasPrefix(line, "rename from "):
			if p := cleanPath(strings.TrimPrefix(line, "rename from ")); p != "" {
				set[p] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func splitDiffGitPaths(rest string) (string, string, bool) {
	// Handles the common unquoted form: a/path b/path.
	if idx := strings.Index(rest, " b/"); idx > 0 {
		return rest[:idx], rest[idx+1:], true
	}
	return "", "", false
}

func listTrackedPaths(ctx context.Context, repoDir string) ([]string, error) {
	raw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	parts := bytes.Split(raw, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out, nil
}
