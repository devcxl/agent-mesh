package app

import (
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func TestTaskGraphBoardEventPatchesReviewAndRefreshesGraph(t *testing.T) {
	graph := &fakeTaskGraph{}
	a := newBoardApp(&fakeBoardActions{})
	a.taskGraph = graph
	a.graphSync = newGraphSyncDebouncer(0, a.RefreshTaskGraphAsync)
	a.SelectTask("t2")
	waitFor(t, "initial graph load", func() bool { return graph.loadCount() >= 1 })

	a.applyBoardEvent(hubclient.BoardEvent{
		EventID: "1000:deps-1",
		Kind:    hubclient.BoardKindReviewRejected,
		Deps: &hubclient.BoardDepsEvent{
			Kind:         hubclient.BoardKindReviewRejected,
			WorkspaceID:  "ws-1",
			TaskID:       "t2",
			ParentTaskID: "t1",
			ReviewNote:   "add tests",
		},
	})

	st := a.State()
	var snapshotNote, cardNote, parent string
	for _, task := range st.Board.Snapshot.Tasks {
		if task.ID == "t2" {
			snapshotNote = task.ReviewNote
			parent = task.ParentTaskID
		}
	}
	if card := st.Board.Kanban.Card("t2"); card != nil {
		cardNote = card.ReviewNote
	}
	if snapshotNote != "add tests" || cardNote != "add tests" || parent != "t1" {
		t.Fatalf("review patch snapshot=%q card=%q parent=%q", snapshotNote, cardNote, parent)
	}
	waitFor(t, "graph reload after review delta", func() bool { return graph.loadCount() >= 2 })
}

func TestTaskGraphBoardEventStaleCursorIgnored(t *testing.T) {
	graph := &fakeTaskGraph{}
	a := newBoardApp(&fakeBoardActions{})
	a.taskGraph = graph
	a.graphSync = newGraphSyncDebouncer(0, a.RefreshTaskGraphAsync)
	a.SelectTask("t2")
	waitFor(t, "initial graph load", func() bool { return graph.loadCount() >= 1 })
	base := graph.loadCount()

	event := hubclient.BoardEvent{
		EventID: "2000:deps-1",
		Kind:    hubclient.BoardKindDecomposed,
		Deps: &hubclient.BoardDepsEvent{
			Kind:        hubclient.BoardKindDecomposed,
			WorkspaceID: "ws-1",
			TaskID:      "t2",
		},
	}
	a.applyBoardEvent(event)
	waitFor(t, "first decomposed load", func() bool { return graph.loadCount() > base })
	after := graph.loadCount()

	// Same cursor replayed must not schedule another load.
	a.applyBoardEvent(event)
	time.Sleep(20 * time.Millisecond)
	if got := graph.loadCount(); got != after {
		t.Fatalf("stale replay triggered %d extra loads", got-after)
	}
}

func TestTaskGraphBoardEventOtherWorkspaceIgnored(t *testing.T) {
	graph := &fakeTaskGraph{}
	a := newBoardApp(&fakeBoardActions{})
	a.taskGraph = graph
	a.graphSync = newGraphSyncDebouncer(0, a.RefreshTaskGraphAsync)
	a.SelectTask("t2")
	waitFor(t, "initial graph load", func() bool { return graph.loadCount() >= 1 })
	base := graph.loadCount()

	a.applyBoardEvent(hubclient.BoardEvent{
		EventID: "3000:deps-1",
		Kind:    hubclient.BoardKindDependenciesChanged,
		Deps: &hubclient.BoardDepsEvent{
			Kind:        hubclient.BoardKindDependenciesChanged,
			WorkspaceID: "ws-other",
			TaskID:      "t2",
		},
	})
	time.Sleep(20 * time.Millisecond)
	if got := graph.loadCount(); got != base {
		t.Fatalf("other-workspace delta triggered %d loads", got-base)
	}
	if st := a.State(); st.Board.Snapshot.WorkspaceID != "ws-1" {
		t.Fatalf("workspace changed to %q", st.Board.Snapshot.WorkspaceID)
	}
}

func TestGraphSyncDebouncerCoalescesBurst(t *testing.T) {
	calls := make(chan string, 4)
	d := newGraphSyncDebouncer(20*time.Millisecond, func(taskID string) {
		calls <- taskID
	})
	d.Schedule("t1")
	d.Schedule("t2")
	d.Schedule("t2")
	var got []string
	select {
	case id := <-calls:
		got = append(got, id)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounced refresh")
	}
	select {
	case id := <-calls:
		got = append(got, id)
	case <-time.After(60 * time.Millisecond):
	}
	if len(got) != 1 {
		t.Fatalf("calls = %v, want exactly one coalesced call", got)
	}
	if got[0] != "t2" {
		t.Fatalf("coalesced task = %q, want t2", got[0])
	}
	d.Stop()
}

func TestGraphSyncDebouncerZeroDelayIsSynchronous(t *testing.T) {
	calls := make(chan string, 4)
	d := newGraphSyncDebouncer(0, func(taskID string) { calls <- taskID })
	d.Schedule("t1")
	d.Schedule("t2")
	close(calls)
	var got []string
	for id := range calls {
		got = append(got, id)
	}
	if len(got) != 2 {
		t.Fatalf("zero-delay calls = %v, want both", got)
	}
	d.Stop()
}
