package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type restoreRepo struct {
	dir        string
	targetTree string
	targetHead string
	laterHead  string
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Restore Test",
		"GIT_AUTHOR_EMAIL=restore-test@example.invalid",
		"GIT_COMMITTER_NAME=Restore Test",
		"GIT_COMMITTER_EMAIL=restore-test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRestoreRepo builds a repo at v1 commit, advances HEAD with a later commit,
// then leaves uncommitted user changes and untracked files that the safety
// snapshot must recover.
func newRestoreRepo(t *testing.T) restoreRepo {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q", "-b", "main")
	runGitTest(t, dir, "config", "user.name", "Restore Test")
	runGitTest(t, dir, "config", "user.email", "restore-test@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "tracked.txt")
	runGitTest(t, dir, "commit", "-q", "-m", "checkpoint state")
	targetHead := runGitTest(t, dir, "rev-parse", "HEAD")
	targetTree := runGitTest(t, dir, "rev-parse", "HEAD^{tree}")

	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("later-commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "tracked.txt")
	runGitTest(t, dir, "commit", "-q", "-m", "later commit")
	laterHead := runGitTest(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("pre-restore-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked-pre-restore.txt"), []byte("keep me recoverable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra-after-checkpoint.txt"), []byte("remove me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return restoreRepo{dir: dir, targetTree: targetTree, targetHead: targetHead, laterHead: laterHead}
}

func assertRepoAtPreRestore(t *testing.T, repo restoreRepo) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(repo.dir, "tracked.txt"))
	if err != nil || string(got) != "pre-restore-work\n" {
		t.Fatalf("tracked.txt changed before restore: %q err=%v", got, err)
	}
	for _, name := range []string{"untracked-pre-restore.txt", "extra-after-checkpoint.txt"} {
		if _, err := os.Stat(filepath.Join(repo.dir, name)); err != nil {
			t.Fatalf("%s missing before restore: %v", name, err)
		}
	}
	if head := runGitTest(t, repo.dir, "rev-parse", "HEAD"); head != repo.laterHead {
		t.Fatalf("HEAD = %s before restore, want %s", head, repo.laterHead)
	}
}

func assertRepoAtTarget(t *testing.T, repo restoreRepo) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(repo.dir, "tracked.txt"))
	if err != nil || string(got) != "v1\n" {
		t.Fatalf("tracked.txt = %q err=%v, want v1", got, err)
	}
	for _, name := range []string{"untracked-pre-restore.txt", "extra-after-checkpoint.txt"} {
		if _, err := os.Stat(filepath.Join(repo.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still present after restore: %v", name, err)
		}
	}
	if head := runGitTest(t, repo.dir, "rev-parse", "HEAD"); head != repo.targetHead {
		t.Fatalf("HEAD = %s after restore, want %s", head, repo.targetHead)
	}
	if branch := runGitTest(t, repo.dir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("branch = %s, want main", branch)
	}
}
