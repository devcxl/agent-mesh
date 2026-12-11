package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeTaskGraph struct {
	mu           sync.Mutex
	graph        hubclient.TaskGraph
	loadErr      error
	addErr       error
	removeErr    error
	decomposeErr error
	rejectErr    error
	resubmitErr  error
	loads        int
	lastAdd      []string
	lastRemove   string
	lastDecom    hubclient.DecomposeInput
	lastReject   string
	resubmits    int
}

func (f *fakeTaskGraph) GetTaskGraph(context.Context, string, string) (hubclient.TaskGraph, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	if f.loadErr != nil {
		return hubclient.TaskGraph{}, f.loadErr
	}
	return f.graph, nil
}

func (f *fakeTaskGraph) AddTaskDependencies(_ context.Context, _, _ string, dependsOn []string, _ string) (hubclient.TaskGraph, []string, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addErr != nil {
		return hubclient.TaskGraph{}, nil, nil, f.addErr
	}
	f.lastAdd = dependsOn
	g := f.graph
	g.Dependencies = append(g.Dependencies, hubclient.TaskRef{TaskID: dependsOn[0], Title: "Dep"})
	f.graph = g
	return g, dependsOn, nil, nil
}

func (f *fakeTaskGraph) RemoveTaskDependency(_ context.Context, _, _, dependsOn, _ string) (hubclient.TaskGraph, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return hubclient.TaskGraph{}, f.removeErr
	}
	f.lastRemove = dependsOn
	g := f.graph
	g.Dependencies = nil
	g.StartAllowed = true
	g.OverrideNeeded = false
	g.Unfinished = nil
	f.graph = g
	return g, nil
}

func (f *fakeTaskGraph) DecomposeTask(_ context.Context, in hubclient.DecomposeInput) (hubclient.TaskGraph, []hubclient.TaskRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.decomposeErr != nil {
		return hubclient.TaskGraph{}, nil, f.decomposeErr
	}
	f.lastDecom = in
	g := f.graph
	g.Subtasks = append(g.Subtasks, hubclient.TaskRef{TaskID: "s-new", Title: in.Subtasks[0].Title})
	f.graph = g
	return g, []hubclient.TaskRef{{TaskID: "s-new", Title: in.Subtasks[0].Title}}, nil
}

func (f *fakeTaskGraph) RejectReview(_ context.Context, _, taskID, note, _ string) (hubclient.RejectReviewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rejectErr != nil {
		return hubclient.RejectReviewResult{}, f.rejectErr
	}
	f.lastReject = note
	return hubclient.RejectReviewResult{Task: hubclient.BoardTask{ID: taskID, ReviewNote: note}}, nil
}

func (f *fakeTaskGraph) loadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads
}

func (f *fakeTaskGraph) added() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lastAdd...)
}

func (f *fakeTaskGraph) removed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastRemove
}

func (f *fakeTaskGraph) decomposed() hubclient.DecomposeInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastDecom
}

func (f *fakeTaskGraph) rejectedNote() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReject
}

func (f *fakeTaskGraph) resubmitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resubmits
}

func (f *fakeTaskGraph) ResubmitReview(_ context.Context, _, taskID, _ string) (hubclient.BoardTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resubmits++
	if f.resubmitErr != nil {
		return hubclient.BoardTask{}, f.resubmitErr
	}
	return hubclient.BoardTask{ID: taskID}, nil
}

func blockedGraph() hubclient.TaskGraph {
	return hubclient.TaskGraph{
		TaskID:         "t1",
		Dependencies:   []hubclient.TaskRef{{TaskID: "d1", Title: "Dep one"}},
		Subtasks:       []hubclient.TaskRef{{TaskID: "s1", Title: "Sub one"}},
		Dependents:     []hubclient.TaskRef{{TaskID: "t2", Title: "Next"}},
		StartAllowed:   false,
		StartReason:    "unfinished dependencies",
		Unfinished:     []hubclient.TaskRef{{TaskID: "d1", Title: "Dep one"}},
		OverrideNeeded: true,
		OverrideToken:  "tok-1",
	}
}

func TestSelectTaskLoadsGraph(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool {
		st := a.State()
		return st.TaskGraph.TaskID == "t1" && st.TaskGraph.Graph.TaskID == "t1" && st.TaskGraph.Graph.OverrideToken == "tok-1"
	})
	if graph.loadCount() == 0 {
		t.Fatal("expected graph load")
	}
	a.CloseTaskDetail()
	if st := a.State(); st.TaskGraph.TaskID != "" {
		t.Fatalf("graph not cleared: %+v", st.TaskGraph)
	}
}

func TestAddAndRemoveDependency(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	board := &fakeBoard{snap: boardStateSnapshot()}
	a := New(Options{
		Auth:         &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:        board,
		BoardActions: &fakeBoardActions{},
		Approvals:    &fakeApprovals{},
		TaskGraph:    graph,
		Cache:        newFakeCache(),
		Now:          func() time.Time { return time.Unix(1000, 0) },
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool { return a.State().TaskGraph.Graph.TaskID == "t1" })
	before := board.callCount()
	a.AddDependency("t1", "d2")
	waitFor(t, "dependency added", func() bool { added := graph.added(); return len(added) == 1 && added[0] == "d2" })
	waitFor(t, "notice", func() bool { return a.State().TaskGraph.Notice == "Dependency added" })
	waitFor(t, "board refreshed", func() bool { return board.callCount() > before })

	a.RemoveDependency("t1", "d1")
	waitFor(t, "dependency removed", func() bool { return graph.removed() == "d1" })
	waitFor(t, "graph unblocked", func() bool { return a.State().TaskGraph.Graph.StartAllowed })
}

func TestDecomposeTaskValidatesTitles(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool { return a.State().TaskGraph.Graph.TaskID == "t1" })
	a.DecomposeTask("t1", []hubclient.SubtaskInput{{Title: "  "}})
	if graph.decomposed().TaskID != "" {
		t.Fatal("empty title must not reach the hub")
	}
	a.DecomposeTask("t1", []hubclient.SubtaskInput{{Title: "Split A"}, {Title: "Split B", DependsOnIndexes: []int32{0}}})
	waitFor(t, "decomposed", func() bool { return len(graph.decomposed().Subtasks) == 2 })
	waitFor(t, "notice", func() bool { return a.State().TaskGraph.Notice == "Created 1 subtasks" })
}

func TestRejectReviewRequiresNote(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool { return a.State().TaskGraph.Graph.TaskID == "t1" })
	a.RejectReview("t1", "")
	if graph.rejectedNote() != "" {
		t.Fatal("reject must be blocked without a note")
	}
	a.SetTaskGraphReviewNote("add tests")
	a.RejectReview("t1", "add tests")
	waitFor(t, "rejected", func() bool { return graph.rejectedNote() == "add tests" })
	waitFor(t, "notice", func() bool { return a.State().TaskGraph.Notice != "" })
	if a.State().TaskGraph.ReviewNote != "" {
		t.Fatal("review note must clear after reject")
	}
}

func TestRejectReviewOfflineGuard(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.SetTaskGraphReviewNote("add tests")
	a.update(func(s *State) { s.Offline = true })
	a.RejectReview("t1", "")
	if graph.rejectedNote() != "" {
		t.Fatal("offline reject must not reach the hub")
	}
}

func TestResubmitReview(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.ResubmitReview("t1")
	waitFor(t, "resubmitted", func() bool { return graph.resubmitCount() == 1 })
	waitFor(t, "notice", func() bool { return a.State().TaskGraph.Notice == "Resubmitted for review" })
}

func TestRequestStartOverrideOpensDialogWithToken(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph()}
	actions := &fakeBoardActions{}
	a := newTagApp(&fakeTagging{}, graph, actions)
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool { return a.State().TaskGraph.Graph.TaskID == "t1" })
	a.SetTaskGraphOverrideNote("known risk")
	a.RequestStartOverride("t1", "known risk")
	dialog := a.State().Board.Dialog
	if dialog == nil || dialog.Kind != DialogStartOverride || dialog.OverrideToken != "tok-1" || dialog.OverrideNote != "known risk" {
		t.Fatalf("dialog = %+v", dialog)
	}
	a.ConfirmBoardDialog()
	waitFor(t, "started", func() bool { return actions.startCount() == 1 })
	if token, note := actions.startOverride(); token != "tok-1" || note != "known risk" {
		t.Fatalf("override = token %q note %q", token, note)
	}
}

func TestRequestStartOverrideFallsBackWhenUnblocked(t *testing.T) {
	graph := &fakeTaskGraph{graph: hubclient.TaskGraph{TaskID: "t1", StartAllowed: true}}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool { return a.State().TaskGraph.Graph.TaskID == "t1" })
	a.RequestStartOverride("t1", "")
	dialog := a.State().Board.Dialog
	if dialog == nil || dialog.Kind != DialogRunTask {
		t.Fatalf("dialog = %+v", dialog)
	}
}

func TestGraphWritePermissionDeniedNotice(t *testing.T) {
	graph := &fakeTaskGraph{graph: blockedGraph(), addErr: connect.NewError(connect.CodePermissionDenied, errors.New("denied"))}
	a := newTagApp(&fakeTagging{}, graph, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "graph loaded", func() bool { return a.State().TaskGraph.Graph.TaskID == "t1" })
	a.AddDependency("t1", "d2")
	waitFor(t, "notice", func() bool {
		return a.State().TaskGraph.Notice == "Operation failed: The workspace policy rejected this action"
	})
}
