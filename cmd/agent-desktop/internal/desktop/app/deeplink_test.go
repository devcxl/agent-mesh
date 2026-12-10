package app

import (
	"context"
	"errors"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func TestParseDeepLink(t *testing.T) {
	tests := []struct {
		raw     string
		want    DeepLink
		wantErr error
	}{
		{raw: "agentmesh://workspace/ws-1", want: DeepLink{WorkspaceID: "ws-1"}},
		{raw: "agentmesh://workspace/ws-1/task/t9", want: DeepLink{WorkspaceID: "ws-1", TaskID: "t9"}},
		{raw: "agentmesh://workspace/ws-1/session/s9", want: DeepLink{WorkspaceID: "ws-1", SessionID: "s9"}},
		{raw: "agentmesh://task/t9?workspace=ws-1", want: DeepLink{WorkspaceID: "ws-1", TaskID: "t9"}},
		{raw: "agentmesh://session/s9?workspace=ws-1", want: DeepLink{WorkspaceID: "ws-1", SessionID: "s9"}},
		{raw: "agentmesh://approval/a9?workspace=ws-1", want: DeepLink{WorkspaceID: "ws-1", ApprovalID: "a9"}},
		{raw: "agentmesh://workspace/ws-1/approval/a9", want: DeepLink{WorkspaceID: "ws-1", ApprovalID: "a9"}},
		{raw: "https://example.com/workspace/ws-1", wantErr: ErrNotDeepLink},
		{raw: "agentmesh://workspace", wantErr: ErrInvalidDeepLink},
		{raw: "agentmesh://workspace/ws-1/unknown/x", wantErr: ErrInvalidDeepLink},
		{raw: "agentmesh://workspace/bad id", wantErr: ErrInvalidDeepLink},
		{raw: "agentmesh://", wantErr: ErrInvalidDeepLink},
	}
	for _, tc := range tests {
		got, err := ParseDeepLink(tc.raw)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: error = %v, want %v", tc.raw, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.raw, err)
			continue
		}
		if got.WorkspaceID != tc.want.WorkspaceID || got.TaskID != tc.want.TaskID || got.SessionID != tc.want.SessionID || got.ApprovalID != tc.want.ApprovalID {
			t.Errorf("%s: got %+v, want %+v", tc.raw, got, tc.want)
		}
	}
}

func TestDeepLinkTab(t *testing.T) {
	if got := (DeepLink{SessionID: "s1"}).Tab(); got != TabSessions {
		t.Fatalf("session tab = %q", got)
	}
	if got := (DeepLink{TaskID: "t1"}).Tab(); got != TabBoard {
		t.Fatalf("task tab = %q", got)
	}
	if got := (DeepLink{ApprovalID: "a1", SessionID: "s1"}).Tab(); got != TabApprovals {
		t.Fatalf("approval tab = %q", got)
	}
}

func TestDeepLinkTaskSelectsCard(t *testing.T) {
	a := newApprovalApp(&fakeApprovalActions{}, nil)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	// Seed a board so SelectTask can find the card.
	a.applyBoardSnapshot(hubclient.BoardSnapshot{
		WorkspaceID: "ws-1",
		Columns:     []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:       []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix"}},
	}, false)
	if err := a.HandleDeepLink(context.Background(), "agentmesh://workspace/ws-1/task/t1"); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.Tab != TabBoard {
		t.Fatalf("tab = %q, want board", st.Tab)
	}
	if st.Board.Kanban.Selected != "t1" {
		t.Fatalf("selected = %q, want t1", st.Board.Kanban.Selected)
	}
}
