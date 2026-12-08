package app

import (
	"errors"
	"testing"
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
