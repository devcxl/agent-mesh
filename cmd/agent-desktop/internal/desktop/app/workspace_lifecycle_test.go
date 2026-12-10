package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func TestSelectWorkspaceCancelsOldSessionStream(t *testing.T) {
	a := New(Options{
		Auth:  &fakeAuth{},
		Board: &fakeBoard{},
		Cache: newFakeCache(),
		Now:   func() time.Time { return time.Unix(1000, 0) },
	})
	cancelled := false
	a.sessionCancel = func() { cancelled = true }
	if err := a.SelectWorkspace(context.Background(), "ws-2"); err != nil {
		t.Fatal(err)
	}
	if !cancelled {
		t.Fatal("switching workspace must cancel the previous session stream")
	}
}

func TestGraphSyncReArmedAfterRelogin(t *testing.T) {
	a := New(Options{
		Auth:  &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board: &fakeBoard{},
		Cache: newFakeCache(),
		Now:   func() time.Time { return time.Unix(1000, 0) },
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := a.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.graphSync.mu.Lock()
	stopped := a.graphSync.stopped
	a.graphSync.mu.Unlock()
	if !stopped {
		t.Fatal("logout must stop the debouncer")
	}
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.graphSync.mu.Lock()
	stopped = a.graphSync.stopped
	a.graphSync.mu.Unlock()
	if stopped {
		t.Fatal("login must reset the debouncer so graph sync keeps working")
	}
}

func TestLogoutClearsSQLiteCache(t *testing.T) {
	cache := newFakeCache()
	a := New(Options{
		Auth:  &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board: &fakeBoard{snap: testSnapshot()},
		Cache: cache,
		Now:   func() time.Time { return time.Unix(1000, 0) },
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := cache.SaveBoard(ctx, testSnapshot()); err != nil {
		t.Fatal(err)
	}
	if err := cache.SaveApprovals(ctx, "ws-1", []hubclient.Approval{{ID: "a1"}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.SaveSessionCursor(ctx, "s1", "1:x"); err != nil {
		t.Fatal(err)
	}
	if err := a.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	if ids, _ := cache.ListWorkspaceIDs(ctx); len(ids) != 0 {
		t.Fatalf("cached boards remain: %v", ids)
	}
	if items, _ := cache.LoadApprovals(ctx, "ws-1"); len(items) != 0 {
		t.Fatalf("cached approvals remain: %+v", items)
	}
	if cursor, _ := cache.LoadSessionCursor(ctx, "s1"); cursor != "" {
		t.Fatalf("cached cursor remains: %q", cursor)
	}
}

// gateBoard blocks FetchBoard for a workspace until its gate is released, so a
// test can force a slow first response to land after a newer switch.
type gateBoard struct {
	mu      sync.Mutex
	snaps   map[string]hubclient.BoardSnapshot
	gates   map[string]chan struct{}
	started map[string]chan struct{}
}

func newGateBoard() *gateBoard {
	return &gateBoard{
		snaps:   map[string]hubclient.BoardSnapshot{},
		gates:   map[string]chan struct{}{},
		started: map[string]chan struct{}{},
	}
}

func (g *gateBoard) set(ws string, snap hubclient.BoardSnapshot, block bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.snaps[ws] = snap
	g.started[ws] = make(chan struct{})
	if block {
		g.gates[ws] = make(chan struct{})
	}
}

func (g *gateBoard) release(ws string) {
	g.mu.Lock()
	gate := g.gates[ws]
	g.mu.Unlock()
	if gate != nil {
		close(gate)
	}
}

func (g *gateBoard) waitStarted(ws string) {
	g.mu.Lock()
	ch := g.started[ws]
	g.mu.Unlock()
	if ch == nil {
		return
	}
	<-ch
}

func (g *gateBoard) FetchBoard(_ context.Context, ws string) (hubclient.BoardSnapshot, error) {
	g.mu.Lock()
	if ch := g.started[ws]; ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	gate := g.gates[ws]
	snap := g.snaps[ws]
	g.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return snap, nil
}

func TestStaleWorkspaceResponseDoesNotOverwriteNewSelection(t *testing.T) {
	board := newGateBoard()
	board.set("ws-1", hubclient.BoardSnapshot{WorkspaceID: "ws-1", BoardName: "old"}, true)
	board.set("ws-2", hubclient.BoardSnapshot{WorkspaceID: "ws-2", BoardName: "new"}, false)

	a := New(Options{
		Auth:  &fakeAuth{},
		Board: board,
		Cache: newFakeCache(),
		Now:   func() time.Time { return time.Unix(1000, 0) },
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.SelectWorkspace(context.Background(), "ws-1")
	}()
	board.waitStarted("ws-1")

	go func() { _ = a.SelectWorkspace(context.Background(), "ws-2") }()
	waitFor(t, "new workspace loaded", func() bool {
		st := a.State()
		return st.CurrentWorkspace == "ws-2" && st.Board.Snapshot.WorkspaceID == "ws-2"
	})

	board.release("ws-1")
	<-done
	time.Sleep(20 * time.Millisecond)
	if st := a.State(); st.Board.Snapshot.WorkspaceID != "ws-2" || st.Board.Snapshot.BoardName != "new" {
		t.Fatalf("stale response overwrote the new workspace: %+v", st.Board.Snapshot)
	}
}
