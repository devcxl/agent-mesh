//go:build !agentmesh_restore_dev

package views

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

func TestRestoreDialogDefaultAlwaysConversationOnlyEvenWithGitMetadata(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Restore = &app.RestoreDialog{
		CheckpointID: "cp-1",
		Step:         app.RestoreStepWarn,
		Selected: app.CheckpointRef{
			ID: "cp-1", Label: "worktree target", MetadataLoaded: true,
			GitTreeSHA: "tree-1", GitHeadSHA: "head-1", GitBranchName: "main",
		},
		FencingToken:   7,
		SafetySnapshot: true,
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Restore conversation history only?",
		"restores ONLY the conversation history",
		"Local files and the Git working tree will NOT be changed",
		"Fencing token: 7",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing conversation-only warning text %q; texts=%v", want, tt.Texts())
		}
	}
	for _, notWant := range []string{
		"This restores the worktree files, Git ref/HEAD and the conversation branch",
		"irreversible",
		"A safety snapshot of the conversation and worktree is created",
	} {
		if tt.HasText(notWant) {
			t.Errorf("default dialog falsely claims destructive restore %q: %v", notWant, tt.Texts())
		}
	}
	if err := tt.Click("Continue"); err != nil {
		t.Fatalf("click continue: %v", err)
	}
	if actions.restoreConfirms != 1 {
		t.Fatalf("confirms = %d", actions.restoreConfirms)
	}
	st.Session.Restore.Step = app.RestoreStepConfirm
	tt.Frame()
	for _, want := range []string{
		"Final confirmation: restore conversation history only",
		"restores ONLY the conversation history",
		"local files and the Git working tree are NOT changed",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing final conversation-only confirmation %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("Final confirmation: restores worktree and conversation") {
		t.Fatalf("default confirmation claims worktree restore: %v", tt.Texts())
	}
	if err := tt.Click("Confirm restore"); err != nil {
		t.Fatalf("click confirm: %v", err)
	}
	if actions.restoreConfirms != 2 {
		t.Fatalf("confirms = %d", actions.restoreConfirms)
	}
}

func TestRestoreDialogDefaultActiveEpochNoteWhenNoFencingToken(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Restore = &app.RestoreDialog{
		CheckpointID: "cp-1",
		Step:         app.RestoreStepWarn,
		Selected:     app.CheckpointRef{ID: "cp-1", Label: "worktree target", MetadataLoaded: true},
		FencingToken: 0,
	}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Restore conversation history only?",
		"If this session has a live execution epoch, the node must hold a matching fencing token",
		"otherwise the Hub rejects the restore without changing any messages or local files",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing active epoch note %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestRestoreBarDefaultFilesNoteConversationOnly(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("restoring restores conversation history only and does NOT change local files or the Git working tree") {
		t.Fatalf("conversation-only checkpoint note missing; texts=%v", tt.Texts())
	}
	if tt.HasText("restoring restores both the conversation and the target worktree") {
		t.Fatalf("default checkpoint note still claims worktree restore: %v", tt.Texts())
	}
}

func TestRestoreStatusDefaultCardsNeverClaimWorktreeRestore(t *testing.T) {
	cases := []struct {
		name     string
		status   *app.CheckpointRestoreStatus
		want     []string
		notWant  []string
		retryBtn bool
	}{
		{
			name: "in progress",
			status: &app.CheckpointRestoreStatus{
				CheckpointID: "cp-1",
				Selected:     app.CheckpointRef{ID: "cp-1", Label: "before fix"},
				Stage:        "pending", InProgress: true,
			},
			want: []string{
				"Restoring conversation history to checkpoint before fix (cp-1) (local files and the Git working tree are not changed)",
			},
			notWant: []string{"Restoring checkpoint before fix (cp-1) (stage:"},
		},
		{
			name: "complete conversation only even if stale disk flag seeded",
			status: &app.CheckpointRestoreStatus{
				CheckpointID: "cp-1",
				Selected:     app.CheckpointRef{ID: "cp-1", Label: "before fix"},
				Stage:        "done", Complete: true, DiskRestored: true,
			},
			want: []string{
				"Restored conversation history to checkpoint before fix. Local files and the Git working tree were NOT changed.",
			},
			notWant: []string{"worktree files, Git state, and conversation branch"},
		},
		{
			name: "failed hub retryable",
			status: &app.CheckpointRestoreStatus{
				CheckpointID: "cp-1",
				Selected:     app.CheckpointRef{ID: "cp-1", Label: "before fix"},
				Stage:        "failed", Retryable: true, Error: "hub unavailable",
			},
			want:     []string{"Restore failed: hub unavailable"},
			notWant:  []string{"Disk restored to checkpoint", "worktree files, Git state, and conversation branch"},
			retryBtn: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := readyState()
			st.Tab = app.TabSessions
			st.Session = sessionState()
			st.Session.RestoreStatus = tc.status
			actions := &fakeActions{}
			shell := &Shell{State: func() app.State { return st }, Actions: actions}
			tt := ui.NewTester(shell.View, 1600, 900)
			tt.Frame()
			texts := strings.Join(tt.Texts(), " | ")
			for _, want := range tc.want {
				if !strings.Contains(texts, want) {
					t.Errorf("missing %q in %v", want, tt.Texts())
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(texts, notWant) {
					t.Errorf("unexpected %q in %v", notWant, tt.Texts())
				}
			}
			_, hasRetry := tt.AccessByRole(ui.RoleButton, "Retry restore")
			if hasRetry != tc.retryBtn {
				t.Errorf("retry button present=%v want=%v", hasRetry, tc.retryBtn)
			}
		})
	}
}
