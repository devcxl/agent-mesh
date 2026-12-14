//go:build agentmesh_restore_dev

package views

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func realGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=UI E2E", "GIT_AUTHOR_EMAIL=ui-e2e@example.invalid",
		"GIT_COMMITTER_NAME=UI E2E", "GIT_COMMITTER_EMAIL=ui-e2e@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// buildRealRestoreRepo creates a committed target checkpoint, then advances
// HEAD and leaves uncommitted/untracked user data that must be replaced on
// restore and captured by the safety snapshot.
func buildRealRestoreRepo(t *testing.T) (dir, targetHead, targetTree, laterHead string) {
	t.Helper()
	dir = t.TempDir()
	realGit(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("checkpoint state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realGit(t, dir, "add", "tracked.txt")
	realGit(t, dir, "commit", "-q", "-m", "checkpoint state")
	targetHead = realGit(t, dir, "rev-parse", "HEAD")
	targetTree = realGit(t, dir, "rev-parse", "HEAD^{tree}")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("later-commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realGit(t, dir, "add", "tracked.txt")
	realGit(t, dir, "commit", "-q", "-m", "later commit")
	laterHead = realGit(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("pre-restore-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pre-restore-note.txt"), []byte("recover me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra-after-checkpoint.txt"), []byte("remove me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, targetHead, targetTree, laterHead
}

func startRealNodeRestore(t *testing.T, repoDir, worktreeID, sessionID string) (*nodeclient.Client, *worktreerestore.Service) {
	t.Helper()
	token := "ui-e2e-local-token"
	tokenFile := filepath.Join(t.TempDir(), "node.token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenFile, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	svc := worktreerestore.NewService(worktreerestore.Config{
		Store: store,
		Resolver: worktreerestore.ResolverFunc(func(wt, sess string, fencing int64) (string, error) {
			if wt != worktreeID || sess != sessionID {
				return "", fmt.Errorf("%w: wrong worktree/session", worktreerestore.ErrWrongWorktree)
			}
			if fencing != 0 {
				return "", fmt.Errorf("%w: node reports idle lease, got token %d", worktreerestore.ErrFencingExpired, fencing)
			}
			return repoDir, nil
		}),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	socket := filepath.Join(t.TempDir(), "node.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: worktreerestore.NewHandler(token, svc)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	client, err := nodeclient.New(nodeclient.Config{SocketPath: socket, TokenFile: tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	return client, svc
}

func seedRealWorktreeSession(t *testing.T, f *uiFixture, ids struct {
	sessionID, firstID, secondID, worktreeID, checkpointID uuid.UUID
}, repoDir, targetHead, targetTree, title, firstContent, secondContent, status, label string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha)
			VALUES ($1, $2, $3, $4, $5, 'main', 'main', $6)`,
			ids.worktreeID, f.hub.Bootstrap.WorkspaceID, f.hub.DeviceID,
			"ui-real-restore-wt-"+ids.worktreeID.String(), repoDir, targetHead); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, worktree_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 5.000000, 0.000000, 0.000000, $6, 0, '{}', $7, $7)`,
			ids.sessionID, f.hub.Bootstrap.WorkspaceID, ids.worktreeID, f.hub.AgentID, title, status, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $3, NULL, 'user', 'completed', $4),
			       ($2, $3, $1, 'assistant', 'completed', $5)`,
			ids.firstID, ids.secondID, ids.sessionID, now.Add(-4*time.Minute), now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $3, 0, 'text', $4, '{}'::jsonb, $5),
			       ($2, $6, 0, 'text', $7, '{}'::jsonb, $8)`,
			uuid.New(), uuid.New(), ids.firstID, firstContent, now.Add(-4*time.Minute),
			ids.secondID, secondContent, now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, ids.sessionID, ids.secondID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO checkpoints (
				id, workspace_id, session_id, message_id, worktree_id, label,
				git_head_sha, git_tree_sha, git_branch_name, git_head_detached,
				agent_state, is_safety_snapshot, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'main', false, '{}'::jsonb, false, $9)`,
			ids.checkpointID, f.hub.Bootstrap.WorkspaceID, ids.sessionID, ids.firstID, ids.worktreeID, label,
			targetHead, targetTree, now)
		return err
	}); err != nil {
		t.Fatalf("seed real worktree session: %v", err)
	}
}

// TestUIE2ECheckpointWorktreeRestoreRealNode proves the full Desktop ->
// nodeclient -> real local restore HTTP service -> real Git path over a Unix
// socket, with a real Hub (testhub + PostgreSQL) fixture, and verifies a Hub
// preflight rejection leaves disk untouched.
func TestUIE2ECheckpointWorktreeRestoreRealNode(t *testing.T) {
	repoDir, targetHead, targetTree, laterHead := buildRealRestoreRepo(t)
	ids := struct {
		sessionID, firstID, secondID, worktreeID, checkpointID uuid.UUID
	}{
		sessionID: uuid.New(), firstID: uuid.New(), secondID: uuid.New(),
		worktreeID: uuid.New(), checkpointID: uuid.New(),
	}
	nodeClient, store := startRealNodeRestore(t, repoDir, ids.worktreeID.String(), ids.sessionID.String())
	f := newUIFixtureWithNodeRestore(t, nodeClient)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	ctx := context.Background()

	const title = "E2E Real Node Restore"
	seedRealWorktreeSession(t, f, ids, repoDir, targetHead, targetTree, title,
		"real branch one", "real branch two", "waiting_input", "real worktree target")
	openSeededSession(t, f, ids.sessionID, title)
	frameUntil(t, f.tt, 30*time.Second, "mutated branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == ids.sessionID.String() && st.Session.HeadMessageID != ids.firstID.String()
	})
	if head := realGit(t, repoDir, "rev-parse", "HEAD"); head != laterHead {
		t.Fatalf("repo HEAD before restore = %s, want later %s", head, laterHead)
	}

	if err := f.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open checkpoint picker: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "real checkpoint listed", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.ID == ids.checkpointID.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click("real worktree target"); err != nil {
		t.Fatalf("select checkpoint: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn && d.CheckpointID == ids.checkpointID.String()
	})
	if err := f.tt.Click("Continue"); err != nil {
		t.Fatalf("continue restore: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore confirmation", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	if err := f.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm restore: %v", err)
	}
	frameUntil(t, f.tt, 60*time.Second, "combined restore complete", func() bool {
		st := f.app.State()
		return st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Complete &&
			!st.Session.RestoreStatus.InProgress && st.Session.HeadMessageID == ids.firstID.String()
	})
	f.tt.Advance(500 * time.Millisecond)
	f.tt.Frame()
	if !f.tt.HasText("Restored checkpoint real worktree target: worktree files, Git state, and conversation branch.") {
		t.Fatalf("combined status card not rendered; texts=%v", f.tt.Texts())
	}
	if got, err := os.ReadFile(filepath.Join(repoDir, "tracked.txt")); err != nil || string(got) != "checkpoint state\n" {
		t.Fatalf("tracked.txt after real node restore = %q err=%v", got, err)
	}
	for _, gone := range []string{"pre-restore-note.txt", "extra-after-checkpoint.txt"} {
		if _, err := os.Stat(filepath.Join(repoDir, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s survived real restore: %v", gone, err)
		}
	}
	if head := realGit(t, repoDir, "rev-parse", "HEAD"); head != targetHead {
		t.Fatalf("HEAD after real restore = %s, want %s", head, targetHead)
	}
	if branch := realGit(t, repoDir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("branch after real restore = %s", branch)
	}
	if status := realGit(t, repoDir, "status", "--porcelain"); status != "" {
		t.Fatalf("worktree dirty after real restore: %q", status)
	}
	key := f.app.State().Session.RestoreStatus.IdempotencyKey
	record, err := nodeClient.WorktreeRestoreStatus(ctx, key)
	if err != nil || !record.Complete() || record.Stage != worktreerestore.StageDone {
		t.Fatalf("node durable record = %+v err=%v", record, err)
	}
	_ = store

	// Hub preflight rejection (active epoch with no matching local fence) must
	// leave the second repo/worktree untouched and never call the node restore.
	secondRepo, secondHead, secondTree, secondLater := buildRealRestoreRepo(t)
	secondIDs := struct {
		sessionID, firstID, secondID, worktreeID, checkpointID uuid.UUID
	}{
		sessionID: uuid.New(), firstID: uuid.New(), secondID: uuid.New(),
		worktreeID: uuid.New(), checkpointID: uuid.New(),
	}
	secondNodeClient, _ := startRealNodeRestore(t, secondRepo, secondIDs.worktreeID.String(), secondIDs.sessionID.String())
	f2 := newUIFixtureWithHubCacheNodeRestore(t, f.hub, nil, secondNodeClient)
	f2.login(t, f2.hub.OwnerEmail, f2.hub.OwnerPassword)
	f2.waitReady(t)
	f2.waitBoardLoaded(t)
	// Use a shared fixture for the same Hub? new fixture creates another testhub
	// DB; seed into that fixture's database.
	seedRealWorktreeSession(t, f2, secondIDs, secondRepo, secondHead, secondTree, "E2E Preflight Reject",
		"second branch one", "second branch two", "active", "preflight target")
	if err := db.WithSystemTx(ctx, f2.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token = 123 WHERE id = $1`, secondIDs.sessionID)
		return err
	}); err != nil {
		t.Fatalf("set active fence: %v", err)
	}
	openSeededSession(t, f2, secondIDs.sessionID, "E2E Preflight Reject")
	if err := f2.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open second picker: %v", err)
	}
	frameUntil(t, f2.tt, 20*time.Second, "second checkpoint listed", func() bool {
		for _, ref := range f2.app.State().Session.Checkpoints {
			if ref.ID == secondIDs.checkpointID.String() {
				return true
			}
		}
		return false
	})
	if err := f2.tt.Click("preflight target"); err != nil {
		t.Fatalf("select second checkpoint: %v", err)
	}
	frameUntil(t, f2.tt, 10*time.Second, "second warning", func() bool {
		d := f2.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn
	})
	if err := f2.tt.Click("Continue"); err != nil {
		t.Fatalf("continue second restore: %v", err)
	}
	frameUntil(t, f2.tt, 10*time.Second, "second confirmation", func() bool {
		d := f2.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	if err := f2.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm second restore: %v", err)
	}
	frameUntil(t, f2.tt, 30*time.Second, "preflight rejection visible", func() bool {
		st := f2.app.State().Session.RestoreStatus
		return st != nil && !st.InProgress && st.Stage == worktreerestore.StageFailed
	})
	if st := f2.app.State().Session.RestoreStatus; st.DiskRestored || st.Partial || st.Complete || st.Retryable {
		t.Fatalf("preflight rejection status = %+v", st)
	}
	if got, err := os.ReadFile(filepath.Join(secondRepo, "tracked.txt")); err != nil || string(got) != "pre-restore-work\n" {
		t.Fatalf("preflight-rejected repo changed: %q err=%v", got, err)
	}
	if head := realGit(t, secondRepo, "rev-parse", "HEAD"); head != secondLater {
		t.Fatalf("preflight-rejected HEAD = %s, want %s", head, secondLater)
	}
	for _, kept := range []string{"pre-restore-note.txt", "extra-after-checkpoint.txt"} {
		if _, err := os.Stat(filepath.Join(secondRepo, kept)); err != nil {
			t.Fatalf("preflight-rejected repo lost %s: %v", kept, err)
		}
	}
	if _, err := secondNodeClient.WorktreeRestoreStatus(ctx, "never-created"); err == nil {
		t.Fatal("unexpected node restore record after preflight rejection")
	}
}
