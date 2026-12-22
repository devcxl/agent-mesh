//go:build !agentmesh_restore_dev

package views

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

type conversationRestoreNodeGuard struct {
	mu    sync.Mutex
	calls []string
}

func (g *conversationRestoreNodeGuard) record(call string) {
	g.mu.Lock()
	g.calls = append(g.calls, call)
	g.mu.Unlock()
}

func (g *conversationRestoreNodeGuard) RestoreWorktree(context.Context, worktreerestore.Request) (worktreerestore.Result, error) {
	g.record("restore")
	return worktreerestore.Result{}, errors.New("node restore endpoint must not be called in default builds")
}

func (g *conversationRestoreNodeGuard) CompleteWorktreeRestore(context.Context, string) (worktreerestore.Result, error) {
	g.record("complete")
	return worktreerestore.Result{}, errors.New("node complete endpoint must not be called in default builds")
}

func (g *conversationRestoreNodeGuard) WorktreeRestoreStatus(context.Context, string) (worktreerestore.Result, error) {
	g.record("status")
	return worktreerestore.Result{}, errors.New("node status endpoint must not be called in default builds")
}

func (g *conversationRestoreNodeGuard) snapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func conversationGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Conversation Restore E2E",
		"GIT_AUTHOR_EMAIL=conversation-restore@example.invalid",
		"GIT_COMMITTER_NAME=Conversation Restore E2E",
		"GIT_COMMITTER_EMAIL=conversation-restore@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type conversationRepoFixture struct {
	dir        string
	targetHead string
	targetTree string
	laterHead  string
}

// buildConversationRestoreRepo creates a real Git repository with committed
// target state, a later commit, and dirty tracked/untracked/ignored files that
// a conversation-only restore must leave byte-for-byte untouched.
func buildConversationRestoreRepo(t *testing.T) conversationRepoFixture {
	t.Helper()
	dir := t.TempDir()
	conversationGit(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("checkpoint state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conversationGit(t, dir, "add", ".gitignore", "tracked.txt")
	conversationGit(t, dir, "commit", "-q", "-m", "checkpoint state")
	targetHead := conversationGit(t, dir, "rev-parse", "HEAD")
	targetTree := conversationGit(t, dir, "rev-parse", "HEAD^{tree}")

	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("later commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conversationGit(t, dir, "add", "tracked.txt")
	conversationGit(t, dir, "commit", "-q", "-m", "later commit")
	laterHead := conversationGit(t, dir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("dirty tracked work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("untracked content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ignored.local"), []byte("ignored content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return conversationRepoFixture{dir: dir, targetHead: targetHead, targetTree: targetTree, laterHead: laterHead}
}

type conversationRepoState struct {
	head   string
	branch string
	refs   string
	status string
	index  []byte
	files  map[string][]byte
}

func snapshotConversationRepo(t *testing.T, dir string) conversationRepoState {
	t.Helper()
	state := conversationRepoState{
		head:   conversationGit(t, dir, "rev-parse", "HEAD"),
		branch: conversationGit(t, dir, "symbolic-ref", "--short", "HEAD"),
		refs:   conversationGit(t, dir, "for-each-ref", "--format=%(refname) %(objectname)"),
		status: conversationGit(t, dir, "status", "--porcelain", "--ignored"),
		files:  map[string][]byte{},
	}
	index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil {
		t.Fatalf("read git index: %v", err)
	}
	state.index = index
	for _, name := range []string{".gitignore", "tracked.txt", "untracked.txt", "ignored.local"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		state.files[name] = data
	}
	return state
}

func assertConversationRepoUnchanged(t *testing.T, before, after conversationRepoState) {
	t.Helper()
	if before.head != after.head {
		t.Fatalf("repo HEAD changed: %s -> %s", before.head, after.head)
	}
	if before.branch != after.branch {
		t.Fatalf("repo branch changed: %s -> %s", before.branch, after.branch)
	}
	if before.refs != after.refs {
		t.Fatalf("repo refs changed:\nbefore:\n%s\nafter:\n%s", before.refs, after.refs)
	}
	if before.status != after.status {
		t.Fatalf("repo status changed:\nbefore:\n%s\nafter:\n%s", before.status, after.status)
	}
	if !bytes.Equal(before.index, after.index) {
		t.Fatalf("repo index bytes changed: %d bytes -> %d bytes", len(before.index), len(after.index))
	}
	for name, want := range before.files {
		got, ok := after.files[name]
		if !ok {
			t.Fatalf("repo file %s missing after restore", name)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("repo file %s changed: %q -> %q", name, want, got)
		}
	}
}

func seedConversationRestoreSession(
	t *testing.T,
	f *uiFixture,
	repoDir, title, label string,
	withGit bool,
	targetHead, targetTree string,
) (sessionID, firstID, secondID, worktreeID, checkpointID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessionID, firstID, secondID, worktreeID, checkpointID = uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	baseSHA := strings.Repeat("0", 40)
	if withGit {
		baseSHA = targetHead
	}
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha)
			VALUES ($1, $2, $3, $4, $5, 'main', 'main', $6)`,
			worktreeID, f.hub.Bootstrap.WorkspaceID, f.hub.DeviceID,
			"ui-conversation-wt-"+worktreeID.String(), repoDir, baseSHA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, worktree_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 5.000000, 0.000000, 0.000000, 'waiting_input', 0, '{}', $6, $6)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, worktreeID, f.hub.AgentID, title, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $3, NULL, 'user', 'completed', $4),
			       ($2, $3, $1, 'assistant', 'completed', $5)`,
			firstID, secondID, sessionID, now.Add(-4*time.Minute), now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $3, 0, 'text', 'conversation branch one', '{}'::jsonb, $5),
			       ($2, $4, 0, 'text', 'conversation branch two', '{}'::jsonb, $6)`,
			uuid.New(), uuid.New(), firstID, secondID, now.Add(-4*time.Minute),
			now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, secondID); err != nil {
			return err
		}
		var cpWorktree *uuid.UUID
		var cpHead, cpTree, cpBranch *string
		if withGit {
			cpWorktree = &worktreeID
			h, tr, br := targetHead, targetTree, "main"
			cpHead, cpTree, cpBranch = &h, &tr, &br
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO checkpoints (
				id, workspace_id, session_id, message_id, worktree_id, label,
				git_head_sha, git_tree_sha, git_branch_name, git_head_detached,
				agent_state, is_safety_snapshot, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, false, '{}'::jsonb, false, $10)`,
			checkpointID, f.hub.Bootstrap.WorkspaceID, sessionID, firstID,
			cpWorktree, label, cpHead, cpTree, cpBranch, now)
		return err
	}); err != nil {
		t.Fatalf("seed conversation restore session: %v", err)
	}
	return sessionID, firstID, secondID, worktreeID, checkpointID
}

func runConversationOnlyRestoreUIFlow(
	t *testing.T,
	f *uiFixture,
	guard *conversationRestoreNodeGuard,
	repo conversationRepoFixture,
	title, label string,
	withGit bool,
) {
	t.Helper()
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	sessionID, firstID, secondID, _, checkpointID := seedConversationRestoreSession(
		t, f, repo.dir, title, label, withGit, repo.targetHead, repo.targetTree)
	before := snapshotConversationRepo(t, repo.dir)

	openSeededSession(t, f, sessionID, title)
	frameUntil(t, f.tt, 30*time.Second, "newer conversation branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() && st.Session.HeadMessageID == secondID.String()
	})

	if err := f.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open checkpoint picker: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "checkpoint listed", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.ID == checkpointID.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click(label); err != nil {
		t.Fatalf("select checkpoint %q: %v", label, err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn && d.CheckpointID == checkpointID.String()
	})
	f.tt.Frame()
	for _, want := range []string{
		"Restore conversation history only?",
		"restores ONLY the conversation history",
		"Local files and the Git working tree will NOT be changed",
	} {
		if !f.tt.HasText(want) {
			t.Fatalf("restore warning missing %q; texts=%v", want, f.tt.Texts())
		}
	}
	for _, forbidden := range []string{
		"This restores the worktree files, Git ref/HEAD and the conversation branch",
		"This operation is irreversible",
	} {
		if f.tt.HasText(forbidden) {
			t.Fatalf("conversation-only warning falsely claims destructive restore %q; texts=%v", forbidden, f.tt.Texts())
		}
	}
	if err := f.tt.Click("Continue"); err != nil {
		t.Fatalf("continue restore: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore confirmation", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	f.tt.Frame()
	for _, want := range []string{
		"Final confirmation: restore conversation history only",
		"restores ONLY the conversation history",
		"local files and the Git working tree are NOT changed",
	} {
		if !f.tt.HasText(want) {
			t.Fatalf("restore confirmation missing %q; texts=%v", want, f.tt.Texts())
		}
	}
	if f.tt.HasText("Final confirmation: restores worktree and conversation") {
		t.Fatalf("conversation-only confirmation claims worktree restore: %v", f.tt.Texts())
	}
	if err := f.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm restore: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "conversation-only restore complete", func() bool {
		st := f.app.State()
		return st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Complete &&
			!st.Session.RestoreStatus.InProgress && st.Session.HeadMessageID == firstID.String()
	})
	f.tt.Advance(500 * time.Millisecond)
	f.tt.Frame()
	statusText := "Restored conversation history to checkpoint " + label + ". Local files and the Git working tree were NOT changed."
	if !f.tt.HasText(statusText) {
		t.Fatalf("persistent conversation-only status card missing %q; texts=%v", statusText, f.tt.Texts())
	}
	if f.tt.HasText("worktree files, Git state, and conversation branch") {
		t.Fatalf("conversation-only UI falsely claimed worktree restore: %v", f.tt.Texts())
	}
	banner := f.app.State().Banner
	if !strings.Contains(banner, "Conversation history restored to checkpoint "+checkpointID.String()) ||
		!strings.Contains(banner, "Local files and the Git working tree were NOT changed") {
		t.Fatalf("conversation-only banner = %q", banner)
	}
	status := f.app.State().Session.RestoreStatus
	if status.DiskRestored || status.Partial || status.CompletionPending {
		t.Fatalf("conversation-only status = %+v", status)
	}
	if calls := guard.snapshot(); len(calls) != 0 {
		t.Fatalf("default build called node restore flow: %v", calls)
	}

	var hubHead uuid.UUID
	if err := db.WithSystemTx(context.Background(), f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, sessionID).Scan(&hubHead)
	}); err != nil {
		t.Fatalf("read restored Hub head: %v", err)
	}
	if hubHead != firstID {
		t.Fatalf("Hub head after conversation-only restore = %s, want %s", hubHead, firstID)
	}

	after := snapshotConversationRepo(t, repo.dir)
	assertConversationRepoUnchanged(t, before, after)

	// The restored conversation branch renders after the snapshot reload.
	f.tt.Advance(2 * time.Second)
	f.tt.Frame()
	if !f.tt.HasText("conversation branch one") {
		t.Fatalf("restored conversation branch not rendered; texts=%v", f.tt.Texts())
	}
}

func TestUIE2EConversationOnlyRestoreWithGitMetadataKeepsWorktreeUnchanged(t *testing.T) {
	repo := buildConversationRestoreRepo(t)
	guard := &conversationRestoreNodeGuard{}
	f := newUIFixtureWithNodeRestore(t, guard)
	runConversationOnlyRestoreUIFlow(t, f, guard, repo, "E2E Conversation Restore Git Metadata", "conversation git target", true)
}

func TestUIE2EConversationOnlyRestoreWithoutGitMetadataKeepsWorktreeUnchanged(t *testing.T) {
	repo := buildConversationRestoreRepo(t)
	guard := &conversationRestoreNodeGuard{}
	f := newUIFixtureWithNodeRestore(t, guard)
	runConversationOnlyRestoreUIFlow(t, f, guard, repo, "E2E Conversation Restore No Git Metadata", "conversation plain target", false)
}

// TestUIE2EConversationOnlyRestoreActiveEpochShowsActionableError proves a
// default-build session with a live execution_fencing_token and no matching
// node fencing token (node reports 0 when it holds no lease) is rejected by
// the read-only Hub preflight with an actionable message, leaves the branch
// head and worktree untouched, and never claims success.
func TestUIE2EConversationOnlyRestoreActiveEpochShowsActionableError(t *testing.T) {
	repo := buildConversationRestoreRepo(t)
	guard := &conversationRestoreNodeGuard{}
	f := newUIFixtureWithNodeRestore(t, guard)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	const title = "E2E Conversation Restore Active Epoch"
	const label = "active epoch target"
	sessionID, firstID, secondID, _, checkpointID := seedConversationRestoreSession(
		t, f, repo.dir, title, label, true, repo.targetHead, repo.targetTree)
	if err := db.WithSystemTx(context.Background(), f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE sessions
			SET status = 'waiting_approval', execution_fencing_token = 123
			WHERE id = $1`, sessionID)
		return err
	}); err != nil {
		t.Fatalf("set active epoch: %v", err)
	}
	before := snapshotConversationRepo(t, repo.dir)

	openSeededSession(t, f, sessionID, title)
	frameUntil(t, f.tt, 30*time.Second, "active epoch session loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() && st.Session.HeadMessageID == secondID.String()
	})
	if token := f.app.State().Node.FencingToken; token != 0 {
		t.Fatalf("node fencing token = %d, want 0 (no lease)", token)
	}
	if err := f.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open checkpoint picker: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "checkpoint listed", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.ID == checkpointID.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click(label); err != nil {
		t.Fatalf("select checkpoint: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn && d.CheckpointID == checkpointID.String()
	})
	f.tt.Frame()
	for _, want := range []string{
		"Restore conversation history only?",
		"If this session has a live execution epoch, the node must hold a matching fencing token",
	} {
		if !f.tt.HasText(want) {
			t.Fatalf("restore warning missing %q; texts=%v", want, f.tt.Texts())
		}
	}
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
	frameUntil(t, f.tt, 30*time.Second, "active epoch preflight rejection", func() bool {
		st := f.app.State().Session.RestoreStatus
		return st != nil && !st.InProgress && st.Stage == worktreerestore.StageFailed && st.Error != ""
	})
	f.tt.Advance(500 * time.Millisecond)
	f.tt.Frame()
	st := f.app.State()
	rs := st.Session.RestoreStatus
	if rs.Complete || rs.DiskRestored || rs.Partial || !rs.Retryable {
		t.Fatalf("active epoch rejection status = %+v (retry must match actionable guidance)", rs)
	}
	if !strings.Contains(rs.Error, "live execution epoch") || !strings.Contains(rs.Error, "matching fencing token") {
		t.Fatalf("active epoch status error is not actionable: %q", rs.Error)
	}
	texts := strings.Join(f.tt.Texts(), " | ")
	if !strings.Contains(texts, "live execution epoch") || !strings.Contains(texts, "matching fencing token") {
		t.Fatalf("active epoch actionable text not rendered: %s", texts)
	}
	if _, ok := f.tt.AccessByRole(ui.RoleButton, "Retry restore"); !ok {
		t.Fatalf("retry button missing for retryable active epoch rejection; accessible=%v", accessibleNames(f.tt))
	}
	if strings.Contains(st.Banner, "Restored") {
		t.Fatalf("active epoch rejection showed success banner: %q", st.Banner)
	}
	if st.Session.HeadMessageID != secondID.String() {
		t.Fatalf("head after active epoch rejection = %q, want %s", st.Session.HeadMessageID, secondID)
	}
	var hubHead uuid.UUID
	if err := db.WithSystemTx(context.Background(), f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, sessionID).Scan(&hubHead)
	}); err != nil {
		t.Fatalf("read Hub head: %v", err)
	}
	if hubHead != secondID {
		t.Fatalf("Hub head after active epoch rejection = %s, want %s (checkpoint message %s untouched)", hubHead, secondID, firstID)
	}
	if calls := guard.snapshot(); len(calls) != 0 {
		t.Fatalf("default build called node restore flow: %v", calls)
	}
	assertConversationRepoUnchanged(t, before, snapshotConversationRepo(t, repo.dir))
}
