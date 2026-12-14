package gitops

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test User",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test User",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	run("init", "-b", "main")
	run("config", "user.name", "Test User")
	run("config", "user.email", "test@example.com")

	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("node_modules/\ntarget/\n.env\n*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".gitignore", "tracked.txt")
	run("commit", "-m", "initial commit")
	return dir
}

func gitTreeFiles(t *testing.T, repoDir, treeSHA string) []string {
	t.Helper()
	raw, err := runGitBytes(context.Background(), repoDir, nil, nil, "ls-tree", "-r", "--name-only", "-z", treeSHA)
	if err != nil {
		t.Fatal(err)
	}
	return splitNullTerminated(raw)
}

func TestCreateSnapshot_ExclusionsAndRefAnchor(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	// Modify tracked file (unstaged) + create staged file + create non-ignored untracked file
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v1-dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, nil, nil, "add", "staged.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "keep_untracked.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Files that MUST be excluded: .gitignore, >10MB, .env*, *.pem, id_rsa
	for rel, content := range map[string][]byte{
		"node_modules/pkg/index.js": []byte("module.exports = {}\n"),
		"target/debug/app":          []byte("binary"),
		"debug.log":                 []byte("log line"),
		".env":                      []byte("SECRET=123\n"),
		".env.local":                []byte("LOCAL_SECRET=456\n"),
		"certs/private.pem":         []byte("PEM"),
		"ssh/id_rsa":                []byte("RSA"),
		"oversized.bin":             bytes.Repeat([]byte("A"), 10*1024*1024+1),
	} {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := CreateSnapshot(ctx, repo, SnapshotOptions{CheckpointID: "cp-1", AnchorRef: true})
	if err != nil {
		t.Fatalf("CreateSnapshot failed: %v", err)
	}

	if snap.BranchName != "main" || snap.HeadDetached {
		t.Fatalf("unexpected branch state: %+v", snap)
	}
	if snap.RefName != "refs/agent-checkpoints/cp-1" {
		t.Fatalf("unexpected RefName: %q", snap.RefName)
	}
	if snap.TreeSHA == "" || snap.StageTreeSHA == "" || snap.HeadSHA == "" {
		t.Fatalf("expected non-empty SHAs: %+v", snap)
	}

	// Verify ref anchors the tree
	refTarget, err := runGit(ctx, repo, nil, nil, "rev-parse", snap.RefName)
	if err != nil || strings.TrimSpace(refTarget) != snap.TreeSHA {
		t.Fatalf("ref target mismatch: got %q err=%v want %q", strings.TrimSpace(refTarget), err, snap.TreeSHA)
	}

	// Verify real repo index still only has .gitignore, tracked.txt, staged.txt (not keep_untracked.go)
	realIndexFilesRaw, err := runGitBytes(ctx, repo, nil, nil, "ls-files", "-z")
	if err != nil {
		t.Fatal(err)
	}
	realIndexFiles := splitNullTerminated(realIndexFilesRaw)
	if slices.Contains(realIndexFiles, "keep_untracked.go") {
		t.Fatalf("snapshot polluted real repo git index: %v", realIndexFiles)
	}

	// Verify snapshot tree contents
	files := gitTreeFiles(t, repo, snap.TreeSHA)
	for _, want := range []string{".gitignore", "tracked.txt", "staged.txt", "keep_untracked.go"} {
		if !slices.Contains(files, want) {
			t.Fatalf("expected %q in snapshot tree, got %v", want, files)
		}
	}
	for _, forbidden := range []string{
		"node_modules/pkg/index.js",
		"target/debug/app",
		"debug.log",
		".env",
		".env.local",
		"certs/private.pem",
		"ssh/id_rsa",
		"oversized.bin",
	} {
		if slices.Contains(files, forbidden) {
			t.Fatalf("forbidden file %q leaked into snapshot tree", forbidden)
		}
	}
}

func TestCreateSnapshotDoesNotLeakRefsByDefault(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	for i := 0; i < 3; i++ {
		snap, err := CreateSnapshot(ctx, repo, SnapshotOptions{CheckpointID: "ephemeral"})
		if err != nil {
			t.Fatalf("CreateSnapshot %d: %v", i, err)
		}
		if snap.RefName != "" {
			t.Fatalf("transient snapshot must not set RefName, got %q", snap.RefName)
		}
		if len(gitTreeFiles(t, repo, snap.TreeSHA)) == 0 {
			t.Fatal("transient snapshot did not produce a usable tree")
		}
	}

	out, err := runGit(ctx, repo, nil, nil, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("transient snapshots leaked checkpoint refs:\n%s", out)
	}
}
