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

func TestRestoreSnapshotPreservesExcludedUntracked(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	files := map[string][]byte{
		"certs/private.pem": []byte("PEM"),
		"ssh/id_rsa":        []byte("RSA"),
		".env.production":   []byte("SECRET=keep\n"),
		"big.bin":           bytes.Repeat([]byte("A"), 128),
	}
	for rel, content := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const maxSize = 96
	cp, err := CreateSnapshot(ctx, repo, SnapshotOptions{CheckpointID: "cp-preserve", MaxFileSizeBytes: maxSize})
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}

	newFile := filepath.Join(repo, "extra", "new.go")
	if err := os.MkdirAll(filepath.Dir(newFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("package extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      cp.TreeSHA,
		TargetBranchName:   cp.BranchName,
		TargetHeadDetached: cp.HeadDetached,
		TargetHeadSHA:      cp.HeadSHA,
		SkipSafetySnapshot: true,
		MaxFileSizeBytes:   maxSize,
	})
	if err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("excluded untracked file %q was removed: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%q content changed: got %q want %q", rel, got, want)
		}
	}
	if _, err := os.Stat(newFile); !os.IsNotExist(err) {
		t.Fatalf("newly added file should be removed, stat err=%v", err)
	}
	if !slices.Contains(res.RemovedUntracked, "extra/new.go") {
		t.Fatalf("expected extra/new.go in RemovedUntracked, got %v", res.RemovedUntracked)
	}
}

func TestRestoreSnapshot_NonDestructiveAndAbortsMerge(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	// Create .gitignored dirs and .env
	for rel, content := range map[string]string{
		"node_modules/dep/index.js": "console.log('dep');\n",
		"target/release/bin":        "elf",
		".env":                      "DB_PASS=keepme\n",
	} {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Dirty tracked file + untracked file before snapshot
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("cp1-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "cp1_untracked.txt"), []byte("keep-at-cp1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cp1, err := CreateSnapshot(ctx, repo, SnapshotOptions{CheckpointID: "cp-before"})
	if err != nil {
		t.Fatalf("CreateSnapshot cp-before failed: %v", err)
	}

	// Commit conflicting change on a branch, switch back, and trigger merge conflict
	if _, err := runGit(ctx, repo, nil, nil, "checkout", "-b", "feature"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("feature-change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, nil, nil, "add", "tracked.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, nil, nil, "commit", "-m", "feature commit"); err != nil {
		t.Fatal(err)
	}

	// Create main2 change to conflict
	if _, err := runGit(ctx, repo, nil, nil, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("main-conflict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, nil, nil, "add", "tracked.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, nil, nil, "commit", "-m", "main conflict commit"); err != nil {
		t.Fatal(err)
	}
	// Start merge that conflicts (ignore expected non-zero exit)
	_, _ = runGit(ctx, repo, nil, nil, "merge", "feature")
	if !gitPathExists(ctx, repo, "MERGE_HEAD") {
		t.Fatal("expected MERGE_HEAD to exist during conflict")
	}

	// Also add newly created non-ignored untracked file after cp-1
	extraPath := filepath.Join(repo, "extra", "newly_added.go")
	if err := os.MkdirAll(filepath.Dir(extraPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraPath, []byte("package extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Restore back to cp-1
	res, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      cp1.TreeSHA,
		TargetBranchName:   cp1.BranchName,
		TargetHeadDetached: cp1.HeadDetached,
		TargetHeadSHA:      cp1.HeadSHA,
		SafetyCheckpointID: "safety-pre-restore",
	})
	if err != nil {
		t.Fatalf("RestoreSnapshot failed: %v", err)
	}

	if res.SafetySnapshot == nil || res.SafetySnapshot.RefName != "refs/agent-checkpoints/safety-pre-restore" {
		t.Fatalf("expected safety snapshot to be created, got %+v", res.SafetySnapshot)
	}
	if !res.AbortedMerge {
		t.Fatalf("expected AbortedMerge=true")
	}
	if gitPathExists(ctx, repo, "MERGE_HEAD") {
		t.Fatalf("MERGE_HEAD still exists after restore")
	}

	// Verify branch & HEAD SHA restored
	branchOut, err := runGit(ctx, repo, nil, nil, "symbolic-ref", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branchOut) != "main" {
		t.Fatalf("expected branch main, got %q err=%v", branchOut, err)
	}
	headOut, err := runGit(ctx, repo, nil, nil, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(headOut) != cp1.HeadSHA {
		t.Fatalf("expected HEAD %s, got %q", cp1.HeadSHA, headOut)
	}

	// Verify cp1 files restored
	gotTracked, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
	if err != nil || string(gotTracked) != "cp1-content\n" {
		t.Fatalf("expected tracked.txt restored to cp1-content, got %q err=%v", gotTracked, err)
	}
	gotUntracked, err := os.ReadFile(filepath.Join(repo, "cp1_untracked.txt"))
	if err != nil || string(gotUntracked) != "keep-at-cp1\n" {
		t.Fatalf("expected cp1_untracked.txt restored, got %q err=%v", gotUntracked, err)
	}

	// Verify newly added non-ignored untracked file was removed
	if _, err := os.Stat(extraPath); !os.IsNotExist(err) {
		t.Fatalf("expected extra/newly_added.go to be removed, stat err=%v", err)
	}
	if !slices.Contains(res.RemovedUntracked, "extra/newly_added.go") {
		t.Fatalf("expected RemovedUntracked to list extra/newly_added.go, got %v", res.RemovedUntracked)
	}

	// Verify .gitignored dirs & .env were PRESERVED!
	for _, preserved := range []string{
		"node_modules/dep/index.js",
		"target/release/bin",
		".env",
	} {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(preserved))); err != nil {
			t.Fatalf("expected %q to be preserved after restore, stat err=%v", preserved, err)
		}
	}
}

func TestRestoreSnapshotStagesAndSafetyRecovery(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	baseHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	baseTree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))

	// Move HEAD forward and leave uncommitted user data that the safety
	// snapshot must preserve.
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("later-commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "tracked.txt")
	mustGit(t, repo, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "later")
	laterHead := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("pre-restore-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked-pre-restore.txt"), []byte("keep me recoverable\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stages []string
	res, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      baseTree,
		TargetBranchName:   "main",
		TargetHeadDetached: false,
		TargetHeadSHA:      baseHead,
		SafetyCheckpointID: "safety-stage-test",
		OnStage:            func(stage string) { stages = append(stages, stage) },
	})
	if err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	wantStages := []string{"safety_snapshot", "restoring_git", "switching_branch"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if res.SafetySnapshot == nil || res.SafetySnapshot.RefName != "refs/agent-checkpoints/safety-stage-test" {
		t.Fatalf("safety snapshot = %+v", res.SafetySnapshot)
	}
	if res.SafetySnapshot.HeadSHA != laterHead || res.SafetySnapshot.BranchName != "main" {
		t.Fatalf("safety head/branch = %+v", res.SafetySnapshot)
	}
	// Target state restored.
	gotTracked, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
	if err != nil || string(gotTracked) != "v1\n" {
		t.Fatalf("tracked.txt = %q err=%v, want v1", gotTracked, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "untracked-pre-restore.txt")); !os.IsNotExist(err) {
		t.Fatalf("untracked pre-restore file was not removed: %v", err)
	}
	if got := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD")); got != baseHead {
		t.Fatalf("HEAD = %s, want %s", got, baseHead)
	}
	// Safety snapshot stores the pre-restore working tree and can recover it.
	if got := strings.TrimSpace(mustGit(t, repo, "show", res.SafetySnapshot.RefName+":tracked.txt")); got != "pre-restore-work" {
		t.Fatalf("safety tracked.txt = %q", got)
	}
	if got := strings.TrimSpace(mustGit(t, repo, "show", res.SafetySnapshot.RefName+":untracked-pre-restore.txt")); got != "keep me recoverable" {
		t.Fatalf("safety untracked = %q", got)
	}
	if _, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      res.SafetySnapshot.TreeSHA,
		TargetBranchName:   res.SafetySnapshot.BranchName,
		TargetHeadDetached: res.SafetySnapshot.HeadDetached,
		TargetHeadSHA:      res.SafetySnapshot.HeadSHA,
		SkipSafetySnapshot: true,
	}); err != nil {
		t.Fatalf("restore from safety snapshot: %v", err)
	}
	recovered, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
	if err != nil || string(recovered) != "pre-restore-work\n" {
		t.Fatalf("recovered tracked.txt = %q err=%v", recovered, err)
	}
	recoveredUntracked, err := os.ReadFile(filepath.Join(repo, "untracked-pre-restore.txt"))
	if err != nil || string(recoveredUntracked) != "keep me recoverable\n" {
		t.Fatalf("recovered untracked = %q err=%v", recoveredUntracked, err)
	}
	if got := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD")); got != laterHead {
		t.Fatalf("recovered HEAD = %s, want %s", got, laterHead)
	}
}

func TestValidateWorktreeRejectsNonRepo(t *testing.T) {
	dir := t.TempDir()
	if err := ValidateWorktree(context.Background(), dir); err == nil {
		t.Fatal("ValidateWorktree accepted a non-git directory")
	}
	repo := initTestRepo(t)
	if err := ValidateWorktree(context.Background(), repo); err != nil {
		t.Fatalf("ValidateWorktree(%q): %v", repo, err)
	}
}

func mustGit(t *testing.T, dir string, args ...string) string {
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
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
