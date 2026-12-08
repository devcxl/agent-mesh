package views

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type nopActions struct{}

func (nopActions) Login(string, string)   {}
func (nopActions) Logout()                {}
func (nopActions) SelectWorkspace(string) {}
func (nopActions) SelectTab(app.Tab)      {}
func (nopActions) Refresh()               {}

func readyState() app.State {
	return app.State{
		Phase:            app.PhaseReady,
		UserName:         "Ada",
		CurrentWorkspace: "ws-1",
		Workspaces:       []app.Workspace{{ID: "ws-1", Name: "Main Space"}},
		Tab:              app.TabBoard,
		PendingApprovals: 1,
		Node:             app.NodeState{Reachable: true, State: "running", Protocol: "v1"},
		Board: app.BoardState{
			Source: app.SourceLive,
			Snapshot: hubclient.BoardSnapshot{
				WorkspaceID: "ws-1",
				BoardName:   "Delivery",
				Columns:     []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}, {ID: "c2", Name: "Done"}},
				Tasks:       []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix login"}},
			},
		},
		Approvals: app.ApprovalsState{
			Source: app.SourceLive,
			Items:  []hubclient.Approval{{ID: "a1", ToolName: "git push", SessionID: "s1", Status: "APPROVAL_STATUS_PENDING"}},
		},
	}
}

func TestLoginViewRenders(t *testing.T) {
	st := app.State{Phase: app.PhaseLoggedOut}
	shell := &Shell{State: func() app.State { return st }, Actions: nopActions{}}
	tt := ui.NewTester(shell.View, 1200, 800)
	tt.Frame()
	if !tt.HasText("Agent Mesh") || !tt.HasText("登录") || !tt.HasText("登录到 Hub") {
		t.Fatalf("login view text missing: %v", tt.Texts())
	}
}

func TestShellBoardAndTabsRender(t *testing.T) {
	st := readyState()
	shell := &Shell{State: func() app.State { return st }, Actions: nopActions{}}
	tt := ui.NewTester(shell.View, 1400, 900)
	tt.Frame()
	for _, want := range []string{"看板", "Main Space", "Delivery", "Ready", "Fix login", "本地节点：在线"} {
		if !tt.HasText(want) {
			t.Errorf("missing text %q", want)
		}
	}

	st.Tab = app.TabApprovals
	tt.Frame()
	if !tt.HasText("审批收件箱") || !tt.HasText("git push") {
		t.Errorf("approvals panel text missing: %v", tt.Texts())
	}
	if !tt.HasText("1 待处理") {
		t.Errorf("approval count missing")
	}

	st.Tab = app.TabSessions
	st.Session = app.SessionState{SessionID: "s1", LastEventID: "9:abc", Source: app.SourceCache}
	tt.Frame()
	for _, want := range []string{"会话 s1", "Last-Event-ID 9:abc"} {
		if !tt.HasText(want) {
			t.Errorf("missing session text %q", want)
		}
	}
}

func TestOfflineBannerRenders(t *testing.T) {
	st := readyState()
	st.Offline = true
	st.Board.Source = app.SourceCache
	st.LastError = "dial tcp: unreachable"
	shell := &Shell{State: func() app.State { return st }, Actions: nopActions{}}
	tt := ui.NewTester(shell.View, 1400, 900)
	tt.Frame()
	if !tt.HasText("离线只读模式") || !tt.HasText("缓存") {
		t.Fatalf("offline banner missing: %v", tt.Texts())
	}
}
