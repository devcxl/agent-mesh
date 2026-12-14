//go:build agentmesh_restore_dev

package views

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

func TestCheckpointRestoreDoubleConfirmation(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Restore = &app.RestoreDialog{CheckpointID: "cp-1", Step: app.RestoreStepWarn, FencingToken: 7, SafetySnapshot: true}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("irreversible") || !tt.HasText("Fencing token: 7") {
		t.Fatalf("warning missing: %v", tt.Texts())
	}
	if !tt.HasText("This restores the worktree files, Git ref/HEAD and the conversation branch") {
		t.Fatalf("combined restore scope missing: %v", tt.Texts())
	}
	if err := tt.Click("Continue"); err != nil {
		t.Fatalf("click continue: %v", err)
	}
	if actions.restoreConfirms != 1 {
		t.Fatalf("confirms = %d", actions.restoreConfirms)
	}

	st.Session.Restore.Step = app.RestoreStepConfirm
	tt.Frame()
	if !tt.HasText("Final confirmation") {
		t.Fatalf("final confirmation missing: %v", tt.Texts())
	}
	if err := tt.Click("Confirm restore"); err != nil {
		t.Fatalf("click confirm: %v", err)
	}
	if actions.restoreConfirms != 2 {
		t.Fatalf("confirms = %d", actions.restoreConfirms)
	}
}

func TestSessionRestoreStatusPartialAndRetry(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.RestoreStatus = &app.CheckpointRestoreStatus{
		CheckpointID: "cp-1",
		Selected:     app.CheckpointRef{ID: "cp-1", Label: "before fix"},
		Stage:        "awaiting_hub",
		DiskRestored: true,
		Partial:      true,
		Retryable:    true,
		Error:        "hub unavailable",
		SafetyRef:    "refs/agent-checkpoints/safety-1",
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Checkpoint restore",
		"Disk restored to checkpoint before fix; conversation branch pending: hub unavailable",
		"refs/agent-checkpoints/safety-1",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing partial restore status %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("Retry restore"); err != nil {
		t.Fatalf("click retry restore: %v", err)
	}
	if actions.restoreRetries != 1 {
		t.Fatalf("retry calls = %d, want 1", actions.restoreRetries)
	}

	st.Session.RestoreStatus.Partial = false
	st.Session.RestoreStatus.Retryable = false
	st.Session.RestoreStatus.Error = "node offline"
	st.Session.RestoreStatus.Stage = "failed"
	tt.Frame()
	if !tt.HasText("Restore failed: node offline") {
		t.Fatalf("missing failed restore status; texts=%v", tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Retry restore"); ok {
		t.Fatal("non-retryable failure must not show Retry restore")
	}
}

func TestSessionRestoreStatusRenderedCards(t *testing.T) {
	cases := []struct {
		name     string
		status   *app.CheckpointRestoreStatus
		want     []string
		notWant  []string
		retryBtn bool
	}{
		{
			name: "combined success",
			status: &app.CheckpointRestoreStatus{
				CheckpointID: "cp-1",
				Selected:     app.CheckpointRef{ID: "cp-1", Label: "before fix"},
				Stage:        "done", Complete: true, DiskRestored: true,
			},
			want: []string{"Restored checkpoint before fix: worktree files, Git state, and conversation branch."},
		},
		{
			name: "conversation only success",
			status: &app.CheckpointRestoreStatus{
				CheckpointID: "cp-1",
				Selected:     app.CheckpointRef{ID: "cp-1", Label: "legacy"},
				Stage:        "done", Complete: true, DiskRestored: false,
			},
			want:    []string{"Restored conversation history to checkpoint legacy. Local files and the Git working tree were NOT changed."},
			notWant: []string{"worktree files, Git state, and conversation branch"},
		},
		{
			name: "completion pending",
			status: &app.CheckpointRestoreStatus{
				CheckpointID: "cp-1",
				Selected:     app.CheckpointRef{ID: "cp-1", Label: "before fix"},
				Stage:        "awaiting_hub", DiskRestored: true, HubRestored: true,
				CompletionPending: true, Retryable: true, Error: "node ack unavailable",
			},
			want:     []string{"Worktree and conversation branch restored; node completion acknowledgment pending: node ack unavailable"},
			notWant:  []string{"Restored checkpoint before fix: worktree files"},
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
