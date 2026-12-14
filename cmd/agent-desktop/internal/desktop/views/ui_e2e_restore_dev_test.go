//go:build agentmesh_restore_dev

package views

import (
	"context"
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

type uiFakeNodeRestore struct {
	mu            sync.Mutex
	calls         []worktreerestore.Request
	completeCalls []string
	lastResult    worktreerestore.Result
	err           error
	onRestore     func(worktreerestore.Request)
}

func (f *uiFakeNodeRestore) RestoreWorktree(_ context.Context, req worktreerestore.Request) (worktreerestore.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	err := f.err
	onRestore := f.onRestore
	f.mu.Unlock()
	if onRestore != nil {
		onRestore(req)
	}
	if err != nil {
		return worktreerestore.Result{}, err
	}
	res := worktreerestore.Result{
		IdempotencyKey: req.IdempotencyKey,
		WorktreeID:     req.WorktreeID,
		SessionID:      req.SessionID,
		CheckpointID:   req.CheckpointID,
		Stage:          worktreerestore.StageAwaitingHub,
		DiskRestored:   true,
		HubPending:     true,
		SafetySnapshot: &worktreerestore.SafetySnapshot{RefName: "refs/agent-checkpoints/ui-safety", TreeSHA: "safety-tree"},
	}
	f.mu.Lock()
	f.lastResult = res
	f.mu.Unlock()
	return res, nil
}

func (f *uiFakeNodeRestore) CompleteWorktreeRestore(_ context.Context, key string) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls = append(f.completeCalls, key)
	return worktreerestore.Result{IdempotencyKey: key, Stage: worktreerestore.StageDone, DiskRestored: true, HubCompleted: true}, nil
}

func (f *uiFakeNodeRestore) WorktreeRestoreStatus(_ context.Context, key string) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastResult, nil
}

func (f *uiFakeNodeRestore) snapshot() ([]worktreerestore.Request, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]worktreerestore.Request(nil), f.calls...), append([]string(nil), f.completeCalls...)
}

// TestUIE2ECheckpointWorktreeRestore drives the combined Desktop restore over
// the real Hub and UI: the agent-node worktree restore is confirmed before the
// Hub conversation branch switch, and a Hub-side rejection leaves an explicit
// retriable "disk restored, conversation branch pending" state in the UI
// instead of claiming full success.
func TestUIE2ECheckpointWorktreeRestore(t *testing.T) {
	nodeRestore := &uiFakeNodeRestore{}
	f := newUIFixtureWithNodeRestore(t, nodeRestore)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	ctx := context.Background()

	const title = "E2E Combined Restore"
	sessionID, firstID, _, worktreeID, checkpointID := seedWorktreeCheckpointSession(
		t, f, title, "restore branch one", "restore branch two", "waiting_input", "worktree target")
	openSeededSession(t, f, sessionID, title)
	frameUntil(t, f.tt, 30*time.Second, "mutated branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() && st.Session.HeadMessageID != firstID.String()
	})

	// Open the real picker, select the checkpoint, and run both confirmations.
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
	if err := f.tt.Click("worktree target"); err != nil {
		t.Fatalf("select checkpoint row: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn && d.CheckpointID == checkpointID.String()
	})
	if err := f.tt.Click("Continue"); err != nil {
		t.Fatalf("continue restore warning: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore final confirmation", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	if err := f.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm restore: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "combined restore complete", func() bool {
		st := f.app.State()
		return st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Complete &&
			!st.Session.RestoreStatus.InProgress && st.Session.HeadMessageID == firstID.String()
	})
	if !strings.Contains(f.app.State().Banner, "Restored checkpoint") {
		t.Fatalf("combined restore banner = %q", f.app.State().Banner)
	}
	f.tt.Advance(500 * time.Millisecond)
	f.tt.Frame()
	if !f.tt.HasText("Restored checkpoint worktree target: worktree files, Git state, and conversation branch.") {
		t.Fatalf("combined success status card not rendered; texts=%v", f.tt.Texts())
	}
	if f.tt.HasText("Disk restored to checkpoint") && !f.tt.HasText("Restored checkpoint") {
		t.Fatalf("combined success rendered as partial: %v", f.tt.Texts())
	}
	nodeCalls, completeCalls := nodeRestore.snapshot()
	if len(nodeCalls) != 1 || len(completeCalls) != 1 || completeCalls[0] != nodeCalls[0].IdempotencyKey {
		t.Fatalf("node restore calls/complete = %d/%v", len(nodeCalls), completeCalls)
	}
	req := nodeCalls[0]
	if req.WorktreeID != worktreeID.String() || req.SessionID != sessionID.String() ||
		req.CheckpointID != checkpointID.String() || req.TargetTreeSHA != "tree-target" ||
		req.TargetHeadSHA != "head-target" || req.TargetBranchName != "main" || req.IdempotencyKey == "" {
		t.Fatalf("node restore request = %+v", req)
	}
	// Real Hub truth: the active branch head is the checkpoint message.
	var hubHead uuid.UUID
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, sessionID).Scan(&hubHead)
	}); err != nil {
		t.Fatalf("read restored head: %v", err)
	}
	if hubHead != firstID {
		t.Fatalf("Hub head after combined restore = %s, want %s", hubHead, firstID)
	}
	f.tt.Advance(2 * time.Second)
	f.tt.Frame()
	if !f.tt.HasText("restore branch one") {
		t.Fatalf("restored branch not rendered; texts=%v", f.tt.Texts())
	}

	// Partial failure: the session becomes terminal between the Hub preflight
	// and the Hub RestoreCheckpoint RPC, so the real Hub rejects after the node
	// already restored disk. The UI must show the explicit pending-conversation
	// state and a Retry action.
	partialTitle := "E2E Partial Restore"
	partialSession, partialFirst, _, _, partialCP := seedWorktreeCheckpointSession(
		t, f, partialTitle, "partial branch one", "partial branch two", "waiting_input", "partial target")
	previousOnRestore := nodeRestore.onRestore
	nodeRestore.mu.Lock()
	nodeRestore.onRestore = func(req worktreerestore.Request) {
		if req.SessionID != partialSession.String() {
			return
		}
		if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE sessions SET status = 'completed' WHERE id = $1`, partialSession)
			return err
		}); err != nil {
			t.Errorf("mark partial session terminal: %v", err)
		}
	}
	nodeRestore.mu.Unlock()
	defer func() {
		nodeRestore.mu.Lock()
		nodeRestore.onRestore = previousOnRestore
		nodeRestore.mu.Unlock()
	}()
	openSeededSession(t, f, partialSession, partialTitle)
	frameUntil(t, f.tt, 30*time.Second, "terminal branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == partialSession.String() && st.Session.Source == app.SourceLive
	})
	if err := f.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open partial checkpoint picker: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "partial checkpoint listed", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.ID == partialCP.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click("partial target"); err != nil {
		t.Fatalf("select partial checkpoint: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "partial restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn
	})
	if err := f.tt.Click("Continue"); err != nil {
		t.Fatalf("continue partial restore: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "partial restore confirmation", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	if err := f.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm partial restore: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "partial restore pending visible", func() bool {
		st := f.app.State()
		return st.Session.SessionID == partialSession.String() &&
			st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Partial &&
			st.Session.RestoreStatus.Retryable && !st.Session.RestoreStatus.InProgress
	})
	f.tt.Advance(time.Second)
	f.tt.Frame()
	partialTexts := strings.Join(f.tt.Texts(), " | ")
	if !strings.Contains(partialTexts, "Disk restored to checkpoint partial target; conversation branch pending") {
		t.Fatalf("partial pending message not visible: %v", f.tt.Texts())
	}
	if _, ok := f.tt.AccessByRole(ui.RoleButton, "Retry restore"); !ok {
		t.Fatalf("retry button missing in partial state; accessible=%v", accessibleNames(f.tt))
	}
	if strings.Contains(f.app.State().Banner, "Restored checkpoint") {
		t.Fatalf("partial failure showed full success banner: %q", f.app.State().Banner)
	}
	var partialHead uuid.UUID
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, partialSession).Scan(&partialHead)
	}); err != nil {
		t.Fatalf("read partial head: %v", err)
	}
	if partialHead == partialFirst {
		t.Fatal("terminal session conversation head unexpectedly changed")
	}
}
