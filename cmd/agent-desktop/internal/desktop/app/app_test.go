package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

type fakeAuth struct {
	authenticated bool
	loginErr      error
	listErr       error
	refreshErr    error
	loginCalls    int
	logoutCalls   int
	workspaces    []hubclient.Workspace
}

func (f *fakeAuth) Authenticated() bool { return f.authenticated }

func (f *fakeAuth) LoginLocal(context.Context, string, string) (hubclient.Tokens, error) {
	f.loginCalls++
	if f.loginErr != nil {
		return hubclient.Tokens{}, f.loginErr
	}
	f.authenticated = true
	return hubclient.Tokens{AccessToken: "a", RefreshToken: "r", UserName: "Ada"}, nil
}

func (f *fakeAuth) RefreshNow(context.Context) (hubclient.Tokens, error) {
	if f.refreshErr != nil {
		return hubclient.Tokens{}, f.refreshErr
	}
	return hubclient.Tokens{AccessToken: "a"}, nil
}

func (f *fakeAuth) Logout(context.Context) error {
	f.authenticated = false
	f.logoutCalls++
	return nil
}

func (f *fakeAuth) ListWorkspaces(context.Context) ([]hubclient.Workspace, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.workspaces, nil
}

type fakeBoard struct {
	mu    sync.Mutex
	snap  hubclient.BoardSnapshot
	err   error
	calls int
}

func (f *fakeBoard) FetchBoard(context.Context, string) (hubclient.BoardSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return hubclient.BoardSnapshot{}, f.err
	}
	return f.snap, nil
}

func (f *fakeBoard) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeApprovals struct {
	items []hubclient.Approval
	err   error
}

func (f *fakeApprovals) ListPendingApprovals(context.Context, string) ([]hubclient.Approval, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.items, nil
}

type fakeNode struct {
	health    nodeclient.Health
	status    nodeclient.Status
	err       error
	statusErr error
}

func (f *fakeNode) Health(context.Context) (nodeclient.Health, error) {
	if f.err != nil {
		return nodeclient.Health{}, f.err
	}
	return f.health, nil
}

func (f *fakeNode) Status(context.Context) (nodeclient.Status, error) {
	if f.statusErr != nil {
		return nodeclient.Status{}, f.statusErr
	}
	if f.err != nil {
		return nodeclient.Status{}, f.err
	}
	return f.status, nil
}

type fakeCache struct {
	mu        sync.Mutex
	boards    map[string]hubclient.BoardSnapshot
	approvals map[string][]hubclient.Approval
	cursors   map[string]string
}

func newFakeCache() *fakeCache {
	return &fakeCache{
		boards:    map[string]hubclient.BoardSnapshot{},
		approvals: map[string][]hubclient.Approval{},
		cursors:   map[string]string{},
	}
}

func (f *fakeCache) SaveBoard(_ context.Context, snap hubclient.BoardSnapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boards[snap.WorkspaceID] = snap
	return nil
}
func (f *fakeCache) LoadBoard(_ context.Context, ws string) (hubclient.BoardSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, ok := f.boards[ws]
	if !ok {
		return hubclient.BoardSnapshot{}, errors.New("missing")
	}
	return snap, nil
}
func (f *fakeCache) Clear(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boards = map[string]hubclient.BoardSnapshot{}
	f.approvals = map[string][]hubclient.Approval{}
	f.cursors = map[string]string{}
	return nil
}
func (f *fakeCache) ListWorkspaceIDs(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for id := range f.boards {
		out = append(out, id)
	}
	return out, nil
}
func (f *fakeCache) SaveApprovals(_ context.Context, ws string, items []hubclient.Approval) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approvals[ws] = items
	return nil
}
func (f *fakeCache) LoadApprovals(_ context.Context, ws string) ([]hubclient.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.approvals[ws], nil
}
func (f *fakeCache) SaveSessionCursor(_ context.Context, id, cursor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cursors[id] = cursor
	return nil
}
func (f *fakeCache) LoadSessionCursor(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cursor, ok := f.cursors[id]
	if !ok {
		return "", errors.New("missing")
	}
	return cursor, nil
}

func testSnapshot() hubclient.BoardSnapshot {
	return hubclient.BoardSnapshot{
		WorkspaceID: "ws-1", BoardID: "b1", BoardName: "Board",
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:   []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix"}},
	}
}

func newTestApp(auth *fakeAuth, board *fakeBoard, approvals *fakeApprovals, node *fakeNode, cache *fakeCache) *App {
	return New(Options{
		Auth:      auth,
		Board:     board,
		Approvals: approvals,
		Node:      node,
		Cache:     cache,
		Now:       func() time.Time { return time.Unix(1000, 0) },
	})
}

func TestLoginSelectsWorkspaceAndLoadsLiveData(t *testing.T) {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	board := &fakeBoard{snap: testSnapshot()}
	approvals := &fakeApprovals{items: []hubclient.Approval{{ID: "a1", ToolName: "git push"}}}
	cache := newFakeCache()
	a := newTestApp(auth, board, approvals, nil, cache)

	if err := a.Login(context.Background(), "ada@example.com", "secret"); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.Phase != PhaseReady || st.UserName != "Ada" {
		t.Fatalf("state = %+v", st)
	}
	if st.CurrentWorkspace != "ws-1" {
		t.Fatalf("workspace = %q", st.CurrentWorkspace)
	}
	if st.Board.Source != SourceLive || len(st.Board.Snapshot.Tasks) != 1 {
		t.Fatalf("board = %+v", st.Board)
	}
	if st.PendingApprovals != 1 || len(st.Approvals.Items) != 1 {
		t.Fatalf("approvals = %+v pending=%d", st.Approvals, st.PendingApprovals)
	}
	if auth.loginCalls != 1 {
		t.Fatalf("login calls = %d", auth.loginCalls)
	}
}

func TestOfflineFallsBackToCache(t *testing.T) {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	board := &fakeBoard{snap: testSnapshot()}
	approvals := &fakeApprovals{}
	cache := newFakeCache()
	cache.SaveBoard(context.Background(), testSnapshot())
	a := newTestApp(auth, board, approvals, nil, cache)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}

	board.err = errors.New("dial tcp: network unreachable")
	if err := a.SelectWorkspace(context.Background(), "ws-1"); err == nil {
		t.Fatal("expected offline error")
	}
	st := a.State()
	if !st.Offline {
		t.Fatalf("expected offline state: %+v", st)
	}
	if st.Board.Source != SourceCache {
		t.Fatalf("board source = %q, want cache", st.Board.Source)
	}
	if len(st.Board.Snapshot.Tasks) != 1 {
		t.Fatalf("cached board empty: %+v", st.Board)
	}
}

func TestLogoutClearsState(t *testing.T) {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	cache := newFakeCache()
	a := newTestApp(auth, &fakeBoard{snap: testSnapshot()}, &fakeApprovals{}, nil, cache)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := a.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.Phase != PhaseLoggedOut || st.CurrentWorkspace != "" || st.PendingApprovals != 0 {
		t.Fatalf("state after logout = %+v", st)
	}
	if auth.logoutCalls != 1 {
		t.Fatalf("logout calls = %d", auth.logoutCalls)
	}
}

func TestNodeSupervisorTransitions(t *testing.T) {
	auth := &fakeAuth{authenticated: true, workspaces: []hubclient.Workspace{{ID: "ws-1"}}}
	node := &fakeNode{
		health: nodeclient.Health{Status: "ok"},
		status: nodeclient.Status{State: "running", Protocol: "v1", FencingToken: 3},
	}
	a := newTestApp(auth, &fakeBoard{}, &fakeApprovals{}, node, newFakeCache())
	a.pollNode(context.Background())
	st := a.State()
	if !st.Node.Reachable || st.Node.State != "running" || st.Node.FencingToken != 3 {
		t.Fatalf("node state = %+v", st.Node)
	}
	node.err = errors.New("connection refused")
	a.pollNode(context.Background())
	st = a.State()
	if st.Node.Reachable {
		t.Fatalf("node should be offline: %+v", st.Node)
	}
}

func TestDeepLinkQueuedUntilReadyAndRouted(t *testing.T) {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}, {ID: "ws-2", Name: "Two"}}}
	cache := newFakeCache()
	a := newTestApp(auth, &fakeBoard{snap: testSnapshot()}, &fakeApprovals{}, nil, cache)
	if err := a.HandleDeepLink(context.Background(), "agentmesh://workspace/ws-2/session/s9"); err != nil {
		t.Fatal(err)
	}
	if a.State().Phase == PhaseReady {
		t.Fatal("should still be logged out")
	}
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.CurrentWorkspace != "ws-2" || st.Session.SessionID != "s9" || st.Tab != TabSessions {
		t.Fatalf("deep link not applied: %+v", st)
	}
}

func TestSessionCursorLoadedFromCache(t *testing.T) {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}}
	cache := newFakeCache()
	_ = cache.SaveSessionCursor(context.Background(), "s1", "7:abc")
	a := newTestApp(auth, &fakeBoard{snap: testSnapshot()}, &fakeApprovals{}, nil, cache)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	st := a.State()
	if st.Tab != TabSessions || st.Session.LastEventID != "7:abc" {
		t.Fatalf("session state = %+v", st.Session)
	}
}

func TestRestoreKeepsSessionWhenRefreshNetworkFails(t *testing.T) {
	auth := &fakeAuth{
		authenticated: true,
		refreshErr:    errors.New("dial tcp: unreachable"),
		listErr:       errors.New("dial tcp: unreachable"),
		workspaces:    []hubclient.Workspace{{ID: "ws-1", Name: "One"}},
	}
	a := newTestApp(auth, &fakeBoard{snap: testSnapshot()}, &fakeApprovals{}, nil, newFakeCache())
	err := a.Restore(context.Background())
	if err == nil {
		t.Fatal("expected restore error")
	}
	st := a.State()
	if st.Phase == PhaseLoggedOut {
		t.Fatal("network failure must not log the user out")
	}
	if !auth.authenticated {
		t.Fatal("tokens should be kept")
	}
	if !st.Offline {
		t.Fatalf("expected offline banner: %+v", st)
	}
}

func TestRestoreOfflineShowsCachedBoard(t *testing.T) {
	auth := &fakeAuth{authenticated: true, listErr: errors.New("dial tcp: unreachable")}
	cache := newFakeCache()
	_ = cache.SaveBoard(context.Background(), testSnapshot())
	a := newTestApp(auth, &fakeBoard{err: errors.New("offline")}, &fakeApprovals{}, nil, cache)
	err := a.Restore(context.Background())
	if err == nil {
		t.Fatal("expected restore error")
	}
	st := a.State()
	if st.Phase != PhaseReady || !st.Offline {
		t.Fatalf("state = %+v", st)
	}
	if len(st.Workspaces) != 1 || st.CurrentWorkspace != "ws-1" {
		t.Fatalf("workspaces = %+v current=%q", st.Workspaces, st.CurrentWorkspace)
	}
	if st.Board.Source != SourceCache || len(st.Board.Snapshot.Tasks) != 1 {
		t.Fatalf("board = %+v", st.Board)
	}
}

func TestNeedsHubSetupStartsInSetupAndConfigureFlipsPhase(t *testing.T) {
	a := New(Options{NeedsHubSetup: true, Now: func() time.Time { return time.Unix(1000, 0) }})
	if st := a.State(); st.Phase != PhaseSetup {
		t.Fatalf("phase = %q, want setup", st.Phase)
	}
	if err := a.Login(context.Background(), "a", "b"); err == nil {
		t.Fatal("login must be blocked before the Hub URL is configured")
	}
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}}
	board := &fakeBoard{snap: testSnapshot()}
	if err := a.Configure("https://hub.example.com/", Options{Auth: auth, Board: board}); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.Phase != PhaseLoggedOut {
		t.Fatalf("phase = %q, want logged-out", st.Phase)
	}
	if st.HubURL != "https://hub.example.com" {
		t.Fatalf("hub url = %q", st.HubURL)
	}
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
}

func TestTailBufferKeepsLastBytes(t *testing.T) {
	buf := newTailBuffer(8)
	if _, err := buf.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "23456789" {
		t.Fatalf("tail = %q", got)
	}
	if got := nodeStderrTail(nil); got != "" {
		t.Fatalf("nil tail = %q", got)
	}
}

func TestSparseBoardSnapshotKeepsWIPLimit(t *testing.T) {
	a := newTestApp(&fakeAuth{}, &fakeBoard{}, &fakeApprovals{}, nil, newFakeCache())
	rich := hubclient.BoardSnapshot{
		WorkspaceID: "ws-1", BoardID: "b1", BoardName: "Board",
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready", WIPLimit: 2}},
		Tasks:   []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix", Tags: []hubclient.TaskTag{{ID: "tag-1", Name: "bug"}}}},
	}
	a.applyBoardSnapshot(rich, false)
	stored := a.applyBoardSnapshot(hubclient.BoardSnapshot{
		Sparse:      true,
		WorkspaceID: "ws-1",
		Columns:     []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:       []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix v2"}},
	}, false)
	if stored.Sparse {
		t.Fatal("persisted snapshot must be the merged rich form")
	}
	st := a.State()
	if got := st.Board.Kanban.Column("c1").WIPLimit; got != 2 {
		t.Fatalf("WIP limit = %d, want 2", got)
	}
	if len(st.Board.Snapshot.Tasks[0].Tags) != 1 {
		t.Fatalf("tags lost: %+v", st.Board.Snapshot.Tasks[0])
	}
	if st.Board.Snapshot.Tasks[0].Title != "Fix v2" {
		t.Fatalf("title = %q", st.Board.Snapshot.Tasks[0].Title)
	}
}
