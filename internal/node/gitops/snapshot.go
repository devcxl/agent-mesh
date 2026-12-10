package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// CheckpointRefPrefix is the Git ref namespace anchoring checkpoint trees against git gc.
	CheckpointRefPrefix = "refs/agent-checkpoints/"
	// DefaultMaxFileSizeBytes is the default 10 MiB per-file limit for checkpoint snapshots.
	DefaultMaxFileSizeBytes int64 = 10 * 1024 * 1024
)

var defaultSensitivePatterns = []string{
	".env*",
	"*.pem",
	"id_rsa",
}

// SnapshotOptions configures checkpoint snapshot creation.
type SnapshotOptions struct {
	// CheckpointID names the refs/agent-checkpoints/<id> anchor. Required when AnchorRef is true.
	CheckpointID string
	// AnchorRef keeps the snapshot tree reachable across git gc by writing
	// refs/agent-checkpoints/<CheckpointID>. Leave false for transient reads (for example the
	// runtime's CurrentTree check) so every check does not leak a permanent ref.
	AnchorRef        bool
	MaxFileSizeBytes int64
	ExcludePatterns  []string
}

// SnapshotResult records the Git state anchored by CreateSnapshot.
type SnapshotResult struct {
	BranchName   string
	HeadDetached bool
	HeadSHA      string
	TreeSHA      string
	StageTreeSHA string
	RefName      string
}

// CreateSnapshot captures the working tree (including uncommitted tracked/untracked changes)
// into a Git tree object using an isolated temporary GIT_INDEX_FILE, excluding .gitignore
// entries, files larger than MaxFileSizeBytes (default 10MB), and sensitive files (.env*, *.pem, id_rsa).
// When AnchorRef is true it also anchors the tree at refs/agent-checkpoints/<id> so git gc keeps
// it; otherwise the tree is transient and only the returned TreeSHA keeps it alive.
func CreateSnapshot(ctx context.Context, repoDir string, opts SnapshotOptions) (*SnapshotResult, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("repoDir is required")
	}

	var refName string
	if opts.AnchorRef {
		if strings.TrimSpace(opts.CheckpointID) == "" {
			return nil, errors.New("CheckpointID is required when AnchorRef is set")
		}
		refName = CheckpointRefPrefix + opts.CheckpointID
		if _, err := runGit(ctx, repoDir, nil, nil, "check-ref-format", refName); err != nil {
			return nil, fmt.Errorf("invalid checkpoint ref %q: %w", refName, err)
		}
	}

	maxSize := opts.MaxFileSizeBytes
	if maxSize <= 0 {
		maxSize = DefaultMaxFileSizeBytes
	}

	res := &SnapshotResult{
		RefName: refName,
	}

	// Capture HEAD commit SHA (may be empty on an unborn branch).
	if headOut, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "HEAD"); err == nil {
		res.HeadSHA = strings.TrimSpace(headOut)
	}

	// Capture current branch or detached state.
	if branchOut, err := runGit(ctx, repoDir, nil, nil, "symbolic-ref", "--short", "-q", "HEAD"); err == nil {
		res.BranchName = strings.TrimSpace(branchOut)
		res.HeadDetached = false
	} else {
		res.HeadDetached = true
	}

	// Capture current staged index tree before building working-tree snapshot.
	// Note: during an unmerged conflict (MERGE_HEAD / rebase), the main index contains
	// stage 1/2/3 entries and `git write-tree` cannot build a single tree from it;
	// leave StageTreeSHA empty in that case so safety snapshots still succeed.
	if stageOut, err := runGit(ctx, repoDir, nil, nil, "write-tree"); err == nil {
		res.StageTreeSHA = strings.TrimSpace(stageOut)
	}

	// Prepare isolated temporary index directory.
	tmpDir, err := os.MkdirTemp("", "agent-mesh-gitindex-*")
	if err != nil {
		return nil, fmt.Errorf("create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tempIdx := filepath.Join(tmpDir, "index")
	idxEnv := []string{"GIT_INDEX_FILE=" + tempIdx}

	if res.HeadSHA != "" {
		if _, err := runGit(ctx, repoDir, idxEnv, nil, "read-tree", "HEAD"); err != nil {
			return nil, fmt.Errorf("git read-tree HEAD: %w", err)
		}
	}

	// Collect tracked files (from current repo index) + non-ignored untracked files.
	trackedRaw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	untrackedRaw, err := runGitBytes(ctx, repoDir, nil, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files --others: %w", err)
	}

	seen := make(map[string]struct{})
	var candidates []string
	for _, rawList := range [][]byte{trackedRaw, untrackedRaw} {
		for _, item := range splitNullTerminated(rawList) {
			if _, ok := seen[item]; !ok {
				seen[item] = struct{}{}
				candidates = append(candidates, item)
			}
		}
	}

	var toAdd []string
	var toRemove []string
	for _, rel := range candidates {
		fullPath := filepath.Join(repoDir, filepath.FromSlash(rel))
		info, statErr := os.Lstat(fullPath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				toRemove = append(toRemove, rel)
				continue
			}
			return nil, fmt.Errorf("lstat %q: %w", rel, statErr)
		}

		// Exclude directories (e.g. gitlinks/submodules unless handled as files) and sensitive/oversized files.
		if info.IsDir() {
			continue
		}
		if isExcludedSnapshotPath(rel, opts.ExcludePatterns) {
			toRemove = append(toRemove, rel)
			continue
		}
		if info.Mode().IsRegular() && info.Size() > maxSize {
			toRemove = append(toRemove, rel)
			continue
		}
		toAdd = append(toAdd, rel)
	}

	if len(toRemove) > 0 {
		stdin := joinNullTerminated(toRemove)
		if _, err := runGit(ctx, repoDir, idxEnv, stdin, "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return nil, fmt.Errorf("git update-index --force-remove: %w", err)
		}
	}
	if len(toAdd) > 0 {
		stdin := joinNullTerminated(toAdd)
		if _, err := runGit(ctx, repoDir, idxEnv, stdin, "update-index", "--add", "-z", "--stdin"); err != nil {
			return nil, fmt.Errorf("git update-index --add: %w", err)
		}
	}

	treeOut, err := runGit(ctx, repoDir, idxEnv, nil, "write-tree")
	if err != nil {
		return nil, fmt.Errorf("git write-tree (snapshot): %w", err)
	}
	res.TreeSHA = strings.TrimSpace(treeOut)

	if opts.AnchorRef {
		if _, err := runGit(ctx, repoDir, nil, nil, "update-ref", refName, res.TreeSHA); err != nil {
			return nil, fmt.Errorf("git update-ref %s: %w", refName, err)
		}
	}

	return res, nil
}

func isExcludedSnapshotPath(rel string, extraPatterns []string) bool {
	base := filepath.Base(filepath.FromSlash(rel))
	lowerBase := strings.ToLower(base)

	for _, pat := range defaultSensitivePatterns {
		if matched, _ := filepath.Match(pat, lowerBase); matched {
			return true
		}
		if matched, _ := filepath.Match(pat, base); matched {
			return true
		}
	}
	for _, pat := range extraPatterns {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if matched, _ := filepath.Match(p, base); matched {
			return true
		}
		if matched, _ := filepath.Match(p, rel); matched {
			return true
		}
	}
	return false
}

func splitNullTerminated(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func joinNullTerminated(paths []string) []byte {
	var b bytes.Buffer
	for _, p := range paths {
		b.WriteString(p)
		b.WriteByte(0)
	}
	return b.Bytes()
}

func runGit(ctx context.Context, repoDir string, extraEnv []string, stdin []byte, args ...string) (string, error) {
	out, err := runGitBytes(ctx, repoDir, extraEnv, stdin, args...)
	return string(out), err
}

func runGitBytes(ctx context.Context, repoDir string, extraEnv []string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoDir
	if len(extraEnv) > 0 {
		cmd.Env = mergeEnvReplacing(os.Environ(), extraEnv)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w (stderr: %s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func mergeEnvReplacing(base []string, overrides []string) []string {
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrideKeys[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, replaced := overrideKeys[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, overrides...)
	return out
}
