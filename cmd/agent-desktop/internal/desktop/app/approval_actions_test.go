package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeApprovalActions struct {
	mu    sync.Mutex
	calls int
	args  struct {
		workspace, approval, decision, modified, note, key string
	}
	result hubclient.ResolveApprovalResult
	err    error
}

func (f *fakeApprovalActions) ResolveApproval(_ context.Context, workspaceID, approvalID, decision, modifiedArgumentsJSON, decisionNote, idempotencyKey string) (hubclient.ResolveApprovalResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.args.workspace, f.args.approval, f.args.decision = workspaceID, approvalID, decision
	f.args.modified, f.args.note, f.args.key = modifiedArgumentsJSON, decisionNote, idempotencyKey
	if f.err != nil {
		return hubclient.ResolveApprovalResult{}, f.err
	}
	return f.result, nil
}

func (f *fakeApprovalActions) snapshot() (int, string, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.args.approval, f.args.decision, f.args.key
}

func (f *fakeApprovalActions) decisionNote() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.args.note
}

func (f *fakeApprovalActions) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func newApprovalApp(actions *fakeApprovalActions, items []hubclient.Approval) *App {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	a := New(Options{
		Auth:            auth,
		Board:           &fakeBoard{snap: testSnapshot()},
		Approvals:       &fakeApprovals{items: items},
		ApprovalActions: actions,
		Cache:           newFakeCache(),
		Now:             func() time.Time { return time.Unix(1000, 0) },
	})
	return a
}

func TestResolveApprovalOptimisticRemoveAndRollback(t *testing.T) {
	actions := &fakeApprovalActions{err: errors.New("hub rejected")}
	items := []hubclient.Approval{
		{ID: "a1", WorkspaceID: "ws-1", SessionID: "s1", ToolName: "git push", Status: "APPROVAL_STATUS_PENDING"},
	}
	a := newApprovalApp(actions, items)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	if a.State().Approvals.Selected != "a1" {
		t.Fatalf("selection = %q", a.State().Approvals.Selected)
	}
	a.ResolveApprovalAsync("a1", "approved", "", "")
	waitFor(t, "rollback", func() bool {
		st := a.State()
		return len(st.Approvals.Items) == 1 && strings.Contains(st.Approvals.Notice, "rolled back")
	})
	if a.State().PendingApprovals != 1 {
		t.Fatalf("pending = %d", a.State().PendingApprovals)
	}

	actions.setErr(nil)
	actions.result = hubclient.ResolveApprovalResult{WonCAS: true}
	a.ResolveApprovalAsync("a1", "approved", "", "")
	waitFor(t, "approval removed", func() bool {
		st := a.State()
		calls, _, _, _ := actions.snapshot()
		return calls >= 2 && len(st.Approvals.Items) == 0 && st.PendingApprovals == 0
	})
	calls, approvalID, decision, key := actions.snapshot()
	if calls < 2 || approvalID != "a1" || decision != "approved" || key == "" {
		t.Fatalf("calls=%d id=%q decision=%q key=%q", calls, approvalID, decision, key)
	}
	if a.State().Approvals.Notice != "Approved" {
		t.Fatalf("notice = %q", a.State().Approvals.Notice)
	}
}

func TestResolveApprovalValidatesModifiedArguments(t *testing.T) {
	actions := &fakeApprovalActions{}
	items := []hubclient.Approval{
		{ID: "a1", WorkspaceID: "ws-1", Status: "APPROVAL_STATUS_PENDING", ArgumentsSnapshotJSON: `{"path":"a"}`},
	}
	a := newApprovalApp(actions, items)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.ResolveApprovalAsync("a1", "modified_approved", `["not","an","object"]`, "")
	if calls, _, _, _ := actions.snapshot(); calls != 0 {
		t.Fatal("invalid JSON must not reach the Hub")
	}
	if !strings.Contains(a.State().Approvals.Notice, "Invalid modified arguments") {
		t.Fatalf("notice = %q", a.State().Approvals.Notice)
	}

	a.ResolveApprovalAsync("a1", "modified_approved", `{"path":"b"}`, "")
	waitFor(t, "modified approval", func() bool {
		calls, _, decision, _ := actions.snapshot()
		return calls == 1 && decision == "modified_approved"
	})
	actions.mu.Lock()
	modified := actions.args.modified
	actions.mu.Unlock()
	if modified != `{"path":"b"}` {
		t.Fatalf("modified args = %q", modified)
	}
}

func TestResolveApprovalOfflineIsReadOnly(t *testing.T) {
	actions := &fakeApprovalActions{}
	items := []hubclient.Approval{{ID: "a1", Status: "APPROVAL_STATUS_PENDING"}}
	a := newApprovalApp(actions, items)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.update(func(s *State) { s.Offline = true })
	a.ResolveApprovalAsync("a1", "approved", "", "")
	if calls, _, _, _ := actions.snapshot(); calls != 0 {
		t.Fatal("offline must not call the Hub")
	}
	if !strings.Contains(a.State().Approvals.Notice, "Offline read-only") {
		t.Fatalf("notice = %q", a.State().Approvals.Notice)
	}
	if len(a.State().Approvals.Items) != 1 {
		t.Fatal("offline must not remove the item")
	}
}

func TestResolveRejectedNeedsReason(t *testing.T) {
	actions := &fakeApprovalActions{}
	items := []hubclient.Approval{{ID: "a1", Status: "APPROVAL_STATUS_PENDING"}}
	a := newApprovalApp(actions, items)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.ResolveApprovalAsync("a1", "rejected", "", "")
	if !strings.Contains(a.State().Approvals.Notice, "reason") {
		t.Fatalf("notice = %q", a.State().Approvals.Notice)
	}
	a.ResolveApprovalAsync("a1", "rejected", "", "unsafe command")
	waitFor(t, "reject call", func() bool {
		calls, _, decision, _ := actions.snapshot()
		return calls == 1 && decision == "rejected"
	})
	if got := actions.decisionNote(); got != "unsafe command" {
		t.Fatalf("decision note = %q, want rejection reason forwarded", got)
	}
}

func TestResolveApprovalNoteIsPartOfIdempotencyKey(t *testing.T) {
	first := approvals.IdempotencyKey("a1", approvals.Rejected, "", "unsafe")
	second := approvals.IdempotencyKey("a1", approvals.Rejected, "", "safe")
	if first == second {
		t.Fatal("different notes must derive different idempotency keys")
	}
	if first != approvals.IdempotencyKey("a1", approvals.Rejected, "", "unsafe") {
		t.Fatal("same note must be stable")
	}
}

func TestDeepLinkApprovalSelectsItem(t *testing.T) {
	items := []hubclient.Approval{
		{ID: "a1", WorkspaceID: "ws-1", SessionID: "s1", Status: "APPROVAL_STATUS_PENDING"},
		{ID: "a2", WorkspaceID: "ws-1", SessionID: "s2", Status: "APPROVAL_STATUS_PENDING"},
	}
	a := newApprovalApp(&fakeApprovalActions{}, items)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleDeepLink(context.Background(), "agentmesh://approval/a2?workspace=ws-1"); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.Tab != TabApprovals || st.Approvals.Selected != "a2" {
		t.Fatalf("state = tab %q selected %q", st.Tab, st.Approvals.Selected)
	}
}

func TestApprovalSessionFilterToggle(t *testing.T) {
	items := []hubclient.Approval{
		{ID: "a1", WorkspaceID: "ws-1", SessionID: "s1", Status: "APPROVAL_STATUS_PENDING"},
		{ID: "a2", WorkspaceID: "ws-1", SessionID: "s2", Status: "APPROVAL_STATUS_PENDING"},
	}
	a := newApprovalApp(&fakeApprovalActions{}, items)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.update(func(s *State) { s.Session.SessionID = "s1" })
	a.ToggleApprovalSessionFilter()
	if a.State().Approvals.Filter.SessionID != "s1" {
		t.Fatalf("filter = %+v", a.State().Approvals.Filter)
	}
	a.ToggleApprovalSessionFilter()
	if a.State().Approvals.Filter.SessionID != "" {
		t.Fatalf("filter = %+v", a.State().Approvals.Filter)
	}
}
