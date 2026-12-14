package views

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
)

func sessionState() app.SessionState {
	unified := "--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-old\n+new\n"
	return app.SessionState{
		SessionID:     "s1",
		WorkspaceID:   "ws-1",
		Status:        "SESSION_STATUS_ACTIVE",
		Streaming:     true,
		FollowEnd:     true,
		Source:        app.SourceLive,
		LastEventID:   "9:abc",
		HeadMessageID: "m1",
		Summary:       "正在修复登录",
		Blocks: []sessions.Block{
			{MessageID: "m1", SeqIndex: 0, Type: sessions.BlockText, Role: "assistant", Content: "Streaming answer", Status: sessions.BlockCompleted},
			{MessageID: "m1", SeqIndex: 1, Type: sessions.BlockThinking, Role: "assistant", Content: "plan",
				Thinking: &sessions.Thinking{Text: "plan the fix", Signature: "sig-1"}, Status: sessions.BlockCompleted},
			{MessageID: "m1", SeqIndex: 2, Type: sessions.BlockToolUse, Role: "assistant", ToolID: "tool-1", ToolCallID: "call-1",
				Content: `{"path":"a"}`, Status: sessions.BlockStreaming, ApprovalID: "a1"},
			{MessageID: "m1", SeqIndex: 3, Type: sessions.BlockToolResult, Role: "tool", Status: sessions.BlockCompleted,
				PayloadJSON: `{"diff":"` + unified + `"}`, Diff: &sessions.Diff{Unified: unified}},
			{MessageID: "m1", SeqIndex: 4, Type: sessions.BlockAttachment, Role: "assistant", AttachmentID: "att-1", Status: sessions.BlockCompleted},
		},
	}
}

func TestSessionViewRendersBlocks(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Session s1", "Streaming", "Last-Event-ID 9:abc",
		"Thinking", "signature preserved", "Tool call", "Tool result", "Changes diff",
		"Approval required", "View approvals (1)", "Checkpoints", "Choose checkpoint", "Restore by ID",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing session text %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("View approvals (1)"); err != nil {
		t.Fatalf("click approval jump: %v", err)
	}
	if actions.selectedApproval != "a1" {
		t.Fatalf("approval jump selected %q", actions.selectedApproval)
	}
}

func TestSessionComposerRendersAndActs(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Status = "SESSION_STATUS_WAITING_INPUT"
	st.Session.Streaming = false
	st.Session.Composer = app.SessionComposer{
		Draft: "next step",
		Attachments: []app.ComposerAttachment{
			{ID: "att-1", Filename: "pixel.png", MimeType: "image/png", SizeBytes: 2048},
		},
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()

	for _, want := range []string{
		"Ready for your next message", "Complete session", "Send message", "Attach file",
		"pixel.png",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing composer text %q; texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.AccessByRole(ui.RoleTextField, "Follow-up message"); !ok {
		t.Fatalf("composer field missing; accessible=%v", accessibleNames(tt))
	}
	if err := tt.Click("Send message"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if actions.composerSends != 1 {
		t.Fatalf("send calls = %d", actions.composerSends)
	}
	if err := tt.Click("Attach file"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if actions.composerAttach != 1 {
		t.Fatalf("attach calls = %d", actions.composerAttach)
	}
	if err := tt.Click("Remove pixel.png"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if actions.composerRemove != "att-1" {
		t.Fatalf("remove = %q", actions.composerRemove)
	}
	if err := tt.Click("Complete session"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if actions.composerCloseReq != 1 {
		t.Fatalf("close requests = %d", actions.composerCloseReq)
	}
}

func TestSessionComposerEnterSendsShiftEnterNewline(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Status = "SESSION_STATUS_WAITING_INPUT"
	st.Session.Streaming = false
	st.Session.Composer = app.SessionComposer{Draft: "hello"}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	clickField(t, tt, "Follow-up message")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if actions.composerSends != 1 {
		t.Fatalf("Enter sent %d times, want 1", actions.composerSends)
	}
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Frame()
	if actions.composerSends != 1 {
		t.Fatalf("Shift+Enter sent the message (%d times)", actions.composerSends)
	}
}

func TestSessionComposerDisabledWhileAgentWorks(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState() // active
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("Agent is working") {
		t.Fatalf("working status missing; texts=%v", tt.Texts())
	}
	for _, name := range []string{"Send message", "Attach file", "Complete session"} {
		access, ok := tt.AccessByRole(ui.RoleButton, name)
		if !ok {
			t.Fatalf("button %q missing; accessible=%v", name, accessibleNames(tt))
		}
		if !access.Disabled {
			t.Fatalf("button %q should be disabled while the agent works", name)
		}
	}
}

func TestSessionFollowControls(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("Pause following"); err != nil {
		t.Fatalf("click follow toggle: %v", err)
	}
	if actions.followEnd == nil || *actions.followEnd {
		t.Fatalf("follow end = %v", actions.followEnd)
	}

	st.Session.FollowEnd = false
	tt.Frame()
	if err := tt.Click("Follow tail"); err != nil {
		t.Fatalf("click follow resume: %v", err)
	}
	if actions.followEnd == nil || !*actions.followEnd {
		t.Fatalf("follow end = %v", actions.followEnd)
	}
	if err := tt.Click("Refresh session"); err != nil {
		t.Fatalf("click refresh: %v", err)
	}
	if actions.sessionRefreshed != 1 {
		t.Fatalf("refresh calls = %d", actions.sessionRefreshed)
	}
}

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

func TestCheckpointBarRequestsRestore(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Checkpoints = []app.CheckpointRef{{ID: "cp-7", Label: "before edit", FromApproval: true}}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("↺ before edit"); err != nil {
		t.Fatalf("click checkpoint chip: %v", err)
	}
	if len(actions.checkpointSelected) != 1 || actions.checkpointSelected[0].ID != "cp-7" {
		t.Fatalf("checkpoint selections = %+v", actions.checkpointSelected)
	}
}

func TestModifiedApproveValidation(t *testing.T) {
	st := readyState()
	st.Tab = app.TabApprovals
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	shell.approvalDraft = &approvalDraft{Mode: "modify", ID: "a1", Args: "[1,2]"}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("Invalid JSON") {
		t.Fatalf("invalid JSON not reported: %v", tt.Texts())
	}
	_ = tt.Click("Submit changes and approve")
	if len(actions.resolved) != 0 {
		t.Fatalf("invalid JSON must not submit: %+v", actions.resolved)
	}

	shell.approvalDraft.Args = `{"path":"b"}`
	tt.Frame()
	if !tt.HasText("Valid JSON object") {
		t.Fatalf("valid JSON not reported: %v", tt.Texts())
	}
	if err := tt.Click("Submit changes and approve"); err != nil {
		t.Fatalf("click submit: %v", err)
	}
	if len(actions.resolved) != 1 {
		t.Fatalf("resolved = %+v", actions.resolved)
	}
	got := actions.resolved[0]
	if got.ID != "a1" || got.Decision != "modified_approved" || got.Args != `{"path":"b"}` {
		t.Fatalf("resolved = %+v", got)
	}
}

func TestApprovalApproveAndRejectActions(t *testing.T) {
	st := readyState()
	st.Tab = app.TabApprovals
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("Approve"); err != nil {
		t.Fatalf("click approve: %v", err)
	}
	if len(actions.resolved) != 1 || actions.resolved[0].Decision != "approved" {
		t.Fatalf("resolved = %+v", actions.resolved)
	}
	if err := tt.Click("Reject"); err != nil {
		t.Fatalf("click reject: %v", err)
	}
	tt.Frame()
	if !tt.HasText("Confirm rejection") {
		t.Fatalf("reject dialog missing: %v", tt.Texts())
	}
	_ = tt.Click("Confirm rejection")
	if len(actions.resolved) != 1 {
		t.Fatal("empty reason must not submit")
	}
	if err := tt.Click("Refresh approvals"); err != nil {
		t.Fatalf("click refresh: %v", err)
	}
	if actions.approvalRefreshed != 1 {
		t.Fatalf("refresh = %d", actions.approvalRefreshed)
	}
}

func TestApprovalArgumentsRedacted(t *testing.T) {
	st := readyState()
	st.Tab = app.TabApprovals
	st.Approvals.Items[0].ArgumentsSnapshotJSON = `{"token":"sk-abcdefghijklmnopqrstuvwxyz123456"}`
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("Arguments (redacted in 1 places)") {
		t.Fatalf("redaction label missing: %v", tt.Texts())
	}
	if err := tt.Click("Arguments (redacted in 1 places)"); err != nil {
		t.Fatalf("expand arguments: %v", err)
	}
	tt.Frame()
	if !tt.HasText("[REDACTED]") {
		t.Fatalf("arguments not redacted: %v", tt.Texts())
	}
}

func TestApprovalOfflineIsReadOnly(t *testing.T) {
	st := readyState()
	st.Tab = app.TabApprovals
	st.Offline = true
	st.Approvals.Source = app.SourceCache
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if _, ok := tt.Find("Approve with changes"); ok {
		t.Fatal("offline approvals must not offer decisions")
	}
	if _, ok := tt.Find("Approve"); ok {
		t.Fatalf("offline approvals must not offer decisions: %v", tt.Texts())
	}
	if !tt.HasText("Read-only") {
		t.Fatalf("read-only hint missing: %v", tt.Texts())
	}
}

func TestCheckpointPickerRendersListAndSelects(t *testing.T) {
	created := time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local)
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Restore = &app.RestoreDialog{Step: app.RestoreStepPick, SafetySnapshot: true}
	st.Session.Checkpoints = []app.CheckpointRef{
		{ID: "cp-2", Label: "after fix", GitBranchName: "feat/checkpoints", GitTreeSHA: "tree2abc", CreatedAt: created},
		{ID: "cp-1", Label: "", GitTreeSHA: "tree1def", IsSafetySnapshot: true, CreatedAt: created.Add(-time.Minute)},
	}
	st.Session.CheckpointsLoadedAt = created
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Choose checkpoint", "Refresh list", "after fix", "feat/checkpoints",
		"Safety snapshot", "Checkpoint cp-1", "tree tree2abc", "Or enter an ID manually", "Use this ID",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing picker text %q; texts=%v", want, tt.Texts())
		}
	}

	if err := tt.Click("Refresh list"); err != nil {
		t.Fatalf("click refresh: %v", err)
	}
	if actions.checkpointRefresh != 1 {
		t.Fatalf("refresh calls = %d", actions.checkpointRefresh)
	}

	if err := tt.Click("after fix"); err != nil {
		t.Fatalf("click checkpoint row: %v", err)
	}
	if len(actions.checkpointSelected) != 1 || actions.checkpointSelected[0].ID != "cp-2" {
		t.Fatalf("checkpoint selections = %+v", actions.checkpointSelected)
	}
	sel := actions.checkpointSelected[0]
	if sel.GitBranchName != "feat/checkpoints" || sel.GitTreeSHA != "tree2abc" || !sel.CreatedAt.Equal(created) {
		t.Fatalf("selected metadata = %+v", sel)
	}
}

func TestCheckpointPickerShowsLoadError(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Restore = &app.RestoreDialog{Step: app.RestoreStepPick}
	st.Session.CheckpointsErr = "刷新检查点失败：连接失败"
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("刷新检查点失败：连接失败") {
		t.Fatalf("picker error missing: %v", tt.Texts())
	}
	if !tt.HasText("This session has no checkpoints") {
		t.Fatalf("empty actionable hint missing: %v", tt.Texts())
	}
}

func TestCheckpointRestoreDialogConversationOnlyWarning(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Restore = &app.RestoreDialog{
		CheckpointID: "cp-legacy",
		Step:         app.RestoreStepWarn,
		Selected: app.CheckpointRef{
			ID: "cp-legacy", Label: "legacy", MetadataLoaded: true,
		},
		SafetySnapshot: true,
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("Restore conversation checkpoint?") {
		t.Fatalf("conversation-only warning title missing: %v", tt.Texts())
	}
	if !tt.HasText("restores ONLY the conversation branch") {
		t.Fatalf("conversation-only warning body missing: %v", tt.Texts())
	}
	if tt.HasText("worktree files/Git HEAD. A Git safety snapshot is created first") {
		t.Fatalf("conversation-only dialog still claims worktree restore: %v", tt.Texts())
	}
	st.Session.Restore.Step = app.RestoreStepConfirm
	tt.Frame()
	if !tt.HasText("Final confirmation: restores conversation branch only") {
		t.Fatalf("conversation-only confirmation title missing: %v", tt.Texts())
	}
	if !tt.HasText("switches ONLY the conversation branch") {
		t.Fatalf("conversation-only confirmation body missing: %v", tt.Texts())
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
			want:    []string{"Restored checkpoint legacy: conversation branch only (this checkpoint has no worktree snapshot)."},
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
