//go:build agentmesh_restore_dev

package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func commitRepoFile(t *testing.T, repo, rel string, content []byte, msg string) string {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", rel)
	mustGit(t, repo, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", msg)
	return strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
}

func writeRepoFile(t *testing.T, repo, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreRejectsProtectedTrackedCollision(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	// Commit a sensitive tracked file, then modify it locally; the safety
	// snapshot excludes it, so resetting to any other target would destroy it.
	commitRepoFile(t, repo, "certs/key.pem", []byte("committed-key\n"), "add tracked cert")
	committedTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))
	writeRepoFile(t, repo, "certs/key.pem", []byte("local-secret-key\n"))
	head := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))

	for name, targetTree := range map[string]string{
		"same tree different content": committedTree,
		"target deletes file":         strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD~1^{tree}")),
	} {
		_, err := RestoreSnapshot(ctx, repo, RestoreOptions{
			TargetTreeSHA:      targetTree,
			TargetBranchName:   "main",
			TargetHeadSHA:      head,
			SafetyCheckpointID: "safety-" + strings.ReplaceAll(name, " ", "-"),
		})
		if !errors.Is(err, ErrProtectedCollision) {
			t.Fatalf("%s: err = %v, want ErrProtectedCollision", name, err)
		}
		got, readErr := os.ReadFile(filepath.Join(repo, "certs", "key.pem"))
		if readErr != nil || string(got) != "local-secret-key\n" {
			t.Fatalf("%s: protected tracked file changed: %q err=%v", name, got, readErr)
		}
	}
}

func TestRestoreRejectsTargetPathCollidingWithIgnoredLocalContent(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	// Target commit tracks .env (forced), matching a common sensitive name.
	writeRepoFile(t, repo, ".env", []byte("TARGET=1\n"))
	mustGit(t, repo, "add", "-f", ".env")
	mustGit(t, repo, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "add env")
	targetTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD~1^{tree}"))
	targetHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD~1"))
	// Replace the working .env with ignored local content.
	writeRepoFile(t, repo, ".env", []byte("LOCAL_SECRET=keep\n"))
	_, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:    targetTree,
		TargetBranchName: "main",
		TargetHeadSHA:    targetHead,
	})
	if !errors.Is(err, ErrProtectedCollision) {
		t.Fatalf("err = %v, want ErrProtectedCollision", err)
	}
	got, err := os.ReadFile(filepath.Join(repo, ".env"))
	if err != nil || string(got) != "LOCAL_SECRET=keep\n" {
		t.Fatalf(".env altered by rejected restore: %q err=%v", got, err)
	}
}

func TestRestorePreservesChangedGitignoreIgnoredContent(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	// Target commit1 ignores only other/; HEAD commit2 ignores local.secret.
	writeRepoFile(t, repo, ".gitignore", []byte("other/\n"))
	mustGit(t, repo, "add", ".gitignore")
	mustGit(t, repo, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "target ignore")
	targetHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	targetTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))

	writeRepoFile(t, repo, ".gitignore", []byte("local.secret\n"))
	writeRepoFile(t, repo, "tracked.txt", []byte("later\n"))
	mustGit(t, repo, "add", ".gitignore", "tracked.txt")
	mustGit(t, repo, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "later ignore")
	laterHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))

	// local.secret is ignored pre-restore, absent from the safety snapshot, and
	// becomes unignored by the target .gitignore after read-tree.
	writeRepoFile(t, repo, "local.secret", []byte("keep-my-secret\n"))
	writeRepoFile(t, repo, "extra-pre-restore.txt", []byte("recoverable\n"))

	res, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      targetTree,
		TargetBranchName:   "main",
		TargetHeadDetached: false,
		TargetHeadSHA:      targetHead,
		SafetyCheckpointID: "safety-ignore-change",
	})
	if err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	if res.SafetySnapshot == nil {
		t.Fatal("missing safety snapshot")
	}
	if _, err := runGit(ctx, repo, nil, nil, "show", res.SafetySnapshot.RefName+":local.secret"); err == nil {
		t.Fatal("ignored file unexpectedly present in safety snapshot")
	}
	got, err := os.ReadFile(filepath.Join(repo, "local.secret"))
	if err != nil || string(got) != "keep-my-secret\n" {
		t.Fatalf("previously ignored local content was destroyed: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "extra-pre-restore.txt")); !os.IsNotExist(err) {
		t.Fatalf("snapshot-recoverable untracked file was not removed: %v", err)
	}
	if strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD")) != targetHead {
		t.Fatal("HEAD did not move to target")
	}
	// local.secret must remain untouched after restore (not staged).
	if status := mustGit(t, repo, "status", "--porcelain", "--ignored"); !strings.Contains(status, "local.secret") {
		t.Fatalf("local.secret missing from status: %q", status)
	}
	_ = laterHead
}

func TestRestoreRollbackPreservesProtectedAndOversizedFiles(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	baseHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	baseTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))
	commitRepoFile(t, repo, "tracked.txt", []byte("later\n"), "later")
	laterHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	writeRepoFile(t, repo, "tracked.txt", []byte("pre-restore-work\n"))
	protected := map[string]string{
		".env.local":           "SECRET=keep\n",
		"certs/private.pem":    "PEM-KEEP\n",
		"oversized-backup.bin": strings.Repeat("Z", 256),
	}
	for rel, content := range protected {
		writeRepoFile(t, repo, rel, []byte(content))
	}
	_, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      baseTree,
		TargetBranchName:   "main",
		TargetHeadSHA:      baseHead,
		MaxFileSizeBytes:   128,
		SafetyCheckpointID: "safety-rollback-protected",
		Fault: func(step string) error {
			if step == "after_read_tree" {
				return errors.New("injected crash after read-tree")
			}
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "injected crash") {
		t.Fatalf("err = %v, want injected failure", err)
	}
	for rel, want := range protected {
		got, readErr := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
		if readErr != nil || string(got) != want {
			t.Fatalf("protected file %q changed after rollback: %q err=%v", rel, got, readErr)
		}
	}
	got, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
	if err != nil || string(got) != "pre-restore-work\n" {
		t.Fatalf("tracked.txt after rollback = %q err=%v", got, err)
	}
	if head := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD")); head != laterHead {
		t.Fatalf("HEAD after rollback = %s, want %s", head, laterHead)
	}
}

func TestRestoreRollbackPreservesIndexStagedStateAndRefs(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	baseHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	baseTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))
	commitRepoFile(t, repo, "tracked.txt", []byte("later\n"), "later")
	laterHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	// Dirty working tree with both staged and unstaged changes plus untracked.
	writeRepoFile(t, repo, "tracked.txt", []byte("unstaged-work\n"))
	writeRepoFile(t, repo, "staged.txt", []byte("staged-content\n"))
	mustGit(t, repo, "add", "staged.txt")
	writeRepoFile(t, repo, "untracked-keep.txt", []byte("keep\n"))
	originalIndexTree := strings.TrimSpace(mustGit(t, repo, "write-tree"))

	for _, step := range []string{"after_read_tree", "after_ref_update", "after_head_switch"} {
		t.Run(step, func(t *testing.T) {
			_, err := RestoreSnapshot(ctx, repo, RestoreOptions{
				TargetTreeSHA:      baseTree,
				TargetBranchName:   "main",
				TargetHeadSHA:      baseHead,
				SafetyCheckpointID: "safety-" + step,
				Fault: func(got string) error {
					if got == step {
						return errors.New("injected failure at " + step)
					}
					return nil
				},
			})
			if err == nil || !strings.Contains(err.Error(), "injected failure") {
				t.Fatalf("err = %v, want injected failure at %s", err, step)
			}
			if got, readErr := os.ReadFile(filepath.Join(repo, "tracked.txt")); readErr != nil || string(got) != "unstaged-work\n" {
				t.Fatalf("tracked working file = %q err=%v", got, readErr)
			}
			if got, readErr := os.ReadFile(filepath.Join(repo, "staged.txt")); readErr != nil || string(got) != "staged-content\n" {
				t.Fatalf("staged file content = %q err=%v", got, readErr)
			}
			if _, statErr := os.Stat(filepath.Join(repo, "untracked-keep.txt")); statErr != nil {
				t.Fatalf("untracked file lost: %v", statErr)
			}
			if tree := strings.TrimSpace(mustGit(t, repo, "write-tree")); tree != originalIndexTree {
				t.Fatalf("index tree = %s, want %s", tree, originalIndexTree)
			}
			if staged := strings.TrimSpace(mustGit(t, repo, "diff", "--cached", "--name-only")); staged != "staged.txt" {
				t.Fatalf("staged changes lost: %q", staged)
			}
			if head := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD")); head != laterHead {
				t.Fatalf("HEAD = %s, want %s", head, laterHead)
			}
			if branch := strings.TrimSpace(mustGit(t, repo, "symbolic-ref", "--short", "HEAD")); branch != "main" {
				t.Fatalf("branch = %s, want main", branch)
			}
			if ref := strings.TrimSpace(mustGit(t, repo, "rev-parse", "refs/heads/main")); ref != laterHead {
				t.Fatalf("refs/heads/main = %s, want %s", ref, laterHead)
			}
		})
	}
}

func TestAnchorCheckpointTreeSurvivesGC(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	writeRepoFile(t, repo, "tracked.txt", []byte("uncommitted-checkpoint\n"))
	writeRepoFile(t, repo, "uncommitted-new.txt", []byte("brand-new\n"))
	snap, err := CreateSnapshot(ctx, repo, SnapshotOptions{CheckpointID: "transient"})
	if err != nil {
		t.Fatal(err)
	}
	if snap.RefName != "" {
		t.Fatalf("transient snapshot anchored unexpectedly: %q", snap.RefName)
	}
	ref, err := AnchorCheckpointTree(ctx, repo, "cp-123", "", snap.TreeSHA)
	if err != nil {
		t.Fatalf("AnchorCheckpointTree: %v", err)
	}
	if ref != "refs/agent-checkpoints/cp-123" {
		t.Fatalf("anchor ref = %q", ref)
	}
	// Diverge the repo and prune all unreachable objects.
	writeRepoFile(t, repo, "tracked.txt", []byte("other\n"))
	mustGit(t, repo, "add", "tracked.txt")
	mustGit(t, repo, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "diverge")
	mustGit(t, repo, "reflog", "expire", "--expire=now", "--all")
	mustGit(t, repo, "gc", "--prune=now", "--aggressive")
	if objType, err := runGit(ctx, repo, nil, nil, "cat-file", "-t", snap.TreeSHA); err != nil || strings.TrimSpace(objType) != "tree" {
		t.Fatalf("anchored tree pruned: type=%q err=%v", strings.TrimSpace(objType), err)
	}
	if _, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      snap.TreeSHA,
		TargetBranchName:   snap.BranchName,
		TargetHeadDetached: snap.HeadDetached,
		TargetHeadSHA:      snap.HeadSHA,
		SafetyCheckpointID: "safety-after-gc",
	}); err != nil {
		t.Fatalf("restore after gc: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(repo, "uncommitted-new.txt"))
	if err != nil || string(got) != "brand-new\n" {
		t.Fatalf("uncommitted new file after gc restore = %q err=%v", got, err)
	}
}

func TestVerifyCheckoutStateDetectsDivergence(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	baseHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	baseTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))
	commitRepoFile(t, repo, "tracked.txt", []byte("later\n"), "later")
	target := RestoreTarget{TreeSHA: baseTree, BranchName: "main", HeadSHA: baseHead}
	if _, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA: baseTree, TargetBranchName: "main", TargetHeadSHA: baseHead,
	}); err != nil {
		t.Fatal(err)
	}
	if err := VerifyCheckoutState(ctx, repo, target); err != nil {
		t.Fatalf("matching checkout rejected: %v", err)
	}
	writeRepoFile(t, repo, "tracked.txt", []byte("changed-after-restore\n"))
	if err := VerifyCheckoutState(ctx, repo, target); !errors.Is(err, ErrCheckoutDiverged) {
		t.Fatalf("working tree divergence error = %v, want ErrCheckoutDiverged", err)
	}
	mustGit(t, repo, "checkout", "--", "tracked.txt")
	writeRepoFile(t, repo, "staged.txt", []byte("staged\n"))
	mustGit(t, repo, "add", "staged.txt")
	if err := VerifyCheckoutState(ctx, repo, target); !errors.Is(err, ErrCheckoutDiverged) {
		t.Fatalf("index divergence error = %v, want ErrCheckoutDiverged", err)
	}
}
