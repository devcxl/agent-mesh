package views

import (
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
		"会话 s1", "流式", "Last-Event-ID 9:abc", "Streaming",
		"思考过程", "签名已保留", "工具调用", "工具结果", "变更 Diff",
		"需要审批", "查看审批 (1)", "检查点", "选择检查点", "按 ID 恢复",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing session text %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("查看审批 (1)"); err != nil {
		t.Fatalf("click approval jump: %v", err)
	}
	if actions.selectedApproval != "a1" {
		t.Fatalf("approval jump selected %q", actions.selectedApproval)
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
	if err := tt.Click("暂停跟随"); err != nil {
		t.Fatalf("click follow toggle: %v", err)
	}
	if actions.followEnd == nil || *actions.followEnd {
		t.Fatalf("follow end = %v", actions.followEnd)
	}

	st.Session.FollowEnd = false
	tt.Frame()
	if err := tt.Click("跟随末尾"); err != nil {
		t.Fatalf("click follow resume: %v", err)
	}
	if actions.followEnd == nil || !*actions.followEnd {
		t.Fatalf("follow end = %v", actions.followEnd)
	}
	if err := tt.Click("刷新会话"); err != nil {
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
	if !tt.HasText("不可撤销") || !tt.HasText("fencing token：7") {
		t.Fatalf("warning missing: %v", tt.Texts())
	}
	if !tt.HasText("本地工作区文件不会被修改") {
		t.Fatalf("conversation-only restore scope missing: %v", tt.Texts())
	}
	if err := tt.Click("继续"); err != nil {
		t.Fatalf("click continue: %v", err)
	}
	if actions.restoreConfirms != 1 {
		t.Fatalf("confirms = %d", actions.restoreConfirms)
	}

	st.Session.Restore.Step = app.RestoreStepConfirm
	tt.Frame()
	if !tt.HasText("最终确认") {
		t.Fatalf("final confirmation missing: %v", tt.Texts())
	}
	if err := tt.Click("确认恢复"); err != nil {
		t.Fatalf("click confirm: %v", err)
	}
	if actions.restoreConfirms != 2 {
		t.Fatalf("confirms = %d", actions.restoreConfirms)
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
	if !tt.HasText("JSON 无效") {
		t.Fatalf("invalid JSON not reported: %v", tt.Texts())
	}
	_ = tt.Click("提交修改并批准")
	if len(actions.resolved) != 0 {
		t.Fatalf("invalid JSON must not submit: %+v", actions.resolved)
	}

	shell.approvalDraft.Args = `{"path":"b"}`
	tt.Frame()
	if !tt.HasText("JSON 对象有效") {
		t.Fatalf("valid JSON not reported: %v", tt.Texts())
	}
	if err := tt.Click("提交修改并批准"); err != nil {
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
	if err := tt.Click("批准"); err != nil {
		t.Fatalf("click approve: %v", err)
	}
	if len(actions.resolved) != 1 || actions.resolved[0].Decision != "approved" {
		t.Fatalf("resolved = %+v", actions.resolved)
	}
	if err := tt.Click("拒绝"); err != nil {
		t.Fatalf("click reject: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认拒绝") {
		t.Fatalf("reject dialog missing: %v", tt.Texts())
	}
	_ = tt.Click("确认拒绝")
	if len(actions.resolved) != 1 {
		t.Fatal("empty reason must not submit")
	}
	if err := tt.Click("刷新审批"); err != nil {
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
	if !tt.HasText("参数（已脱敏 1 处）") {
		t.Fatalf("redaction label missing: %v", tt.Texts())
	}
	if err := tt.Click("参数（已脱敏 1 处）"); err != nil {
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
	if _, ok := tt.Find("修改后批准"); ok {
		t.Fatal("offline approvals must not offer decisions")
	}
	if _, ok := tt.Find("批准"); ok {
		t.Fatalf("offline approvals must not offer decisions: %v", tt.Texts())
	}
	if !tt.HasText("只读") {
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
		"选择检查点", "刷新列表", "after fix", "feat/checkpoints",
		"安全快照", "检查点 cp-1", "tree tree2abc", "或手动输入 ID", "使用此 ID",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing picker text %q; texts=%v", want, tt.Texts())
		}
	}

	if err := tt.Click("刷新列表"); err != nil {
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
	if !tt.HasText("该会话暂无检查点") {
		t.Fatalf("empty actionable hint missing: %v", tt.Texts())
	}
}
