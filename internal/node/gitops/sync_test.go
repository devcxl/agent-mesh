package gitops

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func initRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	runGitT(t, dir, "init", "-b", "main", "--quiet")
	runGitT(t, dir, "config", "user.email", "test@example.invalid")
	runGitT(t, dir, "config", "user.name", "Test")
	return dir
}

func commitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitT(t, dir, "add", name)
	runGitT(t, dir, "commit", "-m", msg, "--quiet")
	return runGitT(t, dir, "rev-parse", "HEAD")
}

func TestPackOutboundBundleWhenUnpushedCommits(t *testing.T) {
	dir := initRepo(t)
	base := commitFile(t, dir, "file.txt", "one\n", "base")
	head := commitFile(t, dir, "file.txt", "two\n", "head")

	outDir := t.TempDir()
	art, err := PackOutbound(context.Background(), dir, OutboundOptions{
		BaseCommitSHA: base,
		OutputDir:     outDir,
		DelegationID:  "d-1",
	})
	if err != nil {
		t.Fatalf("PackOutbound: %v", err)
	}
	if art.Kind != KindGitBundle {
		t.Fatalf("kind = %q, want %q", art.Kind, KindGitBundle)
	}
	if !art.HasUnpushed {
		t.Fatal("expected HasUnpushed")
	}
	if art.HeadCommitSHA != head {
		t.Fatalf("head = %q, want %q", art.HeadCommitSHA, head)
	}
	if art.SizeBytes <= 0 || art.SHA256 == "" {
		t.Fatalf("artifact metadata missing: %+v", art)
	}
	if _, err := os.Stat(art.Path); err != nil {
		t.Fatalf("bundle not written: %v", err)
	}
	runGitT(t, dir, "bundle", "verify", art.Path)
}

func TestPackOutboundPatchForWorkingTreeChanges(t *testing.T) {
	src := initRepo(t)
	base := commitFile(t, src, "file.txt", "one\n", "base")

	// Working-tree-only change.
	if err := os.WriteFile(filepath.Join(src, "file.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	art, err := PackOutbound(context.Background(), src, OutboundOptions{
		BaseCommitSHA: base,
		OutputDir:     t.TempDir(),
		DelegationID:  "d-2",
	})
	if err != nil {
		t.Fatalf("PackOutbound: %v", err)
	}
	if art.Kind != KindGitPatch {
		t.Fatalf("kind = %q, want %q", art.Kind, KindGitPatch)
	}

	cloneDir := filepath.Join(t.TempDir(), "clone")
	clone := exec.Command("git", "clone", "--quiet", src, cloneDir)
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v (%s)", err, out)
	}
	runGitT(t, cloneDir, "checkout", "--quiet", base)
	runGitT(t, cloneDir, "config", "user.email", "test@example.invalid")
	runGitT(t, cloneDir, "config", "user.name", "Test")

	res, err := ApplyIncomingPatch(context.Background(), cloneDir, art.Path)
	if err != nil {
		t.Fatalf("ApplyIncomingPatch: %v", err)
	}
	if !res.Applied || res.MergeStatus != MergeStatusApplied {
		t.Fatalf("unexpected apply result: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "two\n" {
		t.Fatalf("file content = %q, want %q", got, "two\n")
	}

	// A patch touching the same line with stale context must conflict.
	conflicting := filepath.Join(t.TempDir(), "conflict.patch")
	body := "diff --git a/file.txt b/file.txt\n" +
		"--- a/file.txt\n" +
		"+++ b/file.txt\n" +
		"@@ -1 +1 @@\n" +
		"-one\n" +
		"+three\n"
	if err := os.WriteFile(conflicting, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = ApplyIncomingPatch(context.Background(), cloneDir, conflicting)
	if err == nil || !errors.Is(err, ErrPatchConflict) {
		t.Fatalf("expected ErrPatchConflict, got %v (res=%+v)", err, res)
	}
	if res.MergeStatus != MergeStatusConflict {
		t.Fatalf("merge status = %q, want conflict", res.MergeStatus)
	}
}

func TestApplyIncomingPatchCaseCollision(t *testing.T) {
	dir := initRepo(t)
	commitFile(t, dir, "README.md", "original\n", "base")

	patch := filepath.Join(t.TempDir(), "case.patch")
	body := "diff --git a/Readme.md b/Readme.md\n" +
		"new file mode 100644\n" +
		"--- /dev/null\n" +
		"+++ b/Readme.md\n" +
		"@@ -0,0 +1 @@\n" +
		"+collision\n"
	if err := os.WriteFile(patch, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := ApplyIncomingPatch(context.Background(), dir, patch)
	if err == nil || !errors.Is(err, ErrCaseCollision) {
		t.Fatalf("expected ErrCaseCollision, got %v (res=%+v)", err, res)
	}
	if res.MergeStatus != MergeStatusConflict {
		t.Fatalf("merge status = %q, want conflict", res.MergeStatus)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "Readme.md")); !os.IsNotExist(statErr) {
		t.Fatal("case-colliding file must not be written")
	}
}

func TestNormalizeLF(t *testing.T) {
	in := []byte("a\r\nb\r\nc")
	out := NormalizeLF(in)
	if string(out) != "a\nb\nc" {
		t.Fatalf("NormalizeLF = %q", out)
	}
}

func TestPackOutboundResolvesUpstreamBase(t *testing.T) {
	remote := t.TempDir()
	runGitT(t, remote, "init", "--bare", "--quiet")

	dir := initRepo(t)
	base := commitFile(t, dir, "file.txt", "one\n", "base")
	runGitT(t, dir, "remote", "add", "origin", remote)
	runGitT(t, dir, "push", "--quiet", "-u", "origin", "main")
	head := commitFile(t, dir, "file.txt", "two\n", "head")

	art, err := PackOutbound(context.Background(), dir, OutboundOptions{
		OutputDir:    t.TempDir(),
		DelegationID: "d-upstream",
	})
	if err != nil {
		t.Fatalf("PackOutbound: %v", err)
	}
	if art.Kind != KindGitBundle {
		t.Fatalf("kind = %q, want bundle", art.Kind)
	}
	if art.BaseCommitSHA != base || art.HeadCommitSHA != head {
		t.Fatalf("base/head = %q/%q, want %q/%q", art.BaseCommitSHA, art.HeadCommitSHA, base, head)
	}
	runGitT(t, dir, "bundle", "verify", art.Path)
}

func TestPackOutboundRefusesDirtyWorktreeWithUnpushedCommits(t *testing.T) {
	dir := initRepo(t)
	base := commitFile(t, dir, "file.txt", "one\n", "base")
	commitFile(t, dir, "file.txt", "two\n", "head")
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := PackOutbound(context.Background(), dir, OutboundOptions{
		BaseCommitSHA: base,
		OutputDir:     t.TempDir(),
		DelegationID:  "d-dirty",
	})
	if !errors.Is(err, ErrDirtyWorktree) {
		t.Fatalf("expected ErrDirtyWorktree, got %v", err)
	}
}

func TestPackOutboundPatchIncludesUntracked(t *testing.T) {
	src := initRepo(t)
	commitFile(t, src, "file.txt", "one\n", "base")
	if err := os.WriteFile(filepath.Join(src, "file.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "new.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	art, err := PackOutbound(context.Background(), src, OutboundOptions{
		OutputDir:    t.TempDir(),
		DelegationID: "d-untracked",
	})
	if err != nil {
		t.Fatalf("PackOutbound: %v", err)
	}
	if art.Kind != KindGitPatch {
		t.Fatalf("kind = %q, want patch", art.Kind)
	}

	cloneDir := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "--quiet", src, cloneDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v (%s)", err, out)
	}
	runGitT(t, cloneDir, "checkout", "--quiet", art.HeadCommitSHA)
	runGitT(t, cloneDir, "config", "user.email", "test@example.invalid")
	runGitT(t, cloneDir, "config", "user.name", "Test")

	if _, err := ApplyIncomingPatch(context.Background(), cloneDir, art.Path); err != nil {
		t.Fatalf("ApplyIncomingPatch: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, "new.txt"))
	if err != nil || string(got) != "untracked\n" {
		t.Fatalf("untracked file not applied: %q err=%v", got, err)
	}
}

func TestNormalizeOutboundPatchKeepsBinaryBytes(t *testing.T) {
	binary := []byte("diff --git a/x b/x\r\nGIT binary patch\r\nliteral 3\r\nabc\r\n")
	if got := normalizeOutboundPatch(binary); !bytes.Equal(got, binary) {
		t.Fatalf("binary patch was rewritten: %q", got)
	}
	text := []byte("diff --git a/x b/x\r\n--- a/x\r\n+++ b/x\r\n")
	if got := normalizeOutboundPatch(text); string(got) != "diff --git a/x b/x\n--- a/x\n+++ b/x\n" {
		t.Fatalf("text patch not normalized: %q", got)
	}
}
