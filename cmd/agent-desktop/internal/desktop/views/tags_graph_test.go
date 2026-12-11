package views

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func tagsReadyState() app.State {
	st := readyState()
	st.Tab = app.TabTags
	st.Tags = app.TagsState{
		Source: app.SourceLive,
		Suggestions: []hubclient.TagSuggestion{
			{TaskID: "t1", TaskTitle: "Fix login", ClassifierRunID: "run-1", TagID: "tag-1", TagName: "bug", Confidence: "0.900", Reason: "stack trace"},
			{TaskID: "t2", TaskTitle: "Ship desktop", ClassifierRunID: "run-2", ProposedName: "release", Confidence: "0.500"},
		},
		Vocabulary: []hubclient.Tag{
			{ID: "tag-1", Name: "bug", Description: "defects", Color: "#e5484d"},
			{ID: "tag-2", Name: "old", Color: "#64748b", Archived: true},
		},
	}
	return st
}

func TestTagsTabRendersInboxAndVocabulary(t *testing.T) {
	st := tagsReadyState()
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Suggestion inbox", "Tag library", "Fix login", "bug", "0.900", "stack trace",
		"Apply \"bug\"", "Dismiss \"bug\"", "Apply \"release\"", "Dismiss \"release\"", "Proposed tag",
		"defects", "Archive \"bug\"", "Restore \"old\"", "Show archived",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing tag text %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestTagSuggestionAcceptAndDismiss(t *testing.T) {
	st := tagsReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("Apply \"bug\""); err != nil {
		t.Fatalf("click apply: %v", err)
	}
	if len(actions.accepted) != 1 || actions.accepted[0].TagID != "tag-1" || actions.accepted[0].RunID != "run-1" {
		t.Fatalf("accept = %+v", actions.accepted)
	}
	if err := tt.Click("Dismiss \"bug\""); err != nil {
		t.Fatalf("click dismiss: %v", err)
	}
	if len(actions.dismissed) != 1 || actions.dismissed[0].TagID != "tag-1" {
		t.Fatalf("dismiss = %+v", actions.dismissed)
	}
	if err := tt.Click("Dismiss \"release\""); err != nil {
		t.Fatalf("click proposed dismiss: %v", err)
	}
	if len(actions.dismissed) != 2 || actions.dismissed[1].Proposed != "release" || actions.dismissed[1].TagID != "" {
		t.Fatalf("proposed dismiss = %+v", actions.dismissed)
	}
}

func TestTagVocabularyArchiveAndToggle(t *testing.T) {
	st := tagsReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("Archive \"bug\""); err != nil {
		t.Fatalf("click archive: %v", err)
	}
	if len(actions.archives) != 1 || actions.archives[0].ID != "tag-1" || !actions.archives[0].Archive {
		t.Fatalf("archive = %+v", actions.archives)
	}
	if err := tt.Click("Restore \"old\""); err != nil {
		t.Fatalf("click restore: %v", err)
	}
	if len(actions.archives) != 2 || actions.archives[1].Archive {
		t.Fatalf("restore = %+v", actions.archives)
	}
	if err := tt.Click("Show archived"); err != nil {
		t.Fatalf("toggle archived: %v", err)
	}
	if actions.archivedToggle != 1 {
		t.Fatalf("toggle = %d", actions.archivedToggle)
	}
}

func TestTagVocabularyCreateUsesDraft(t *testing.T) {
	st := tagsReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	shell.tagName = "regression"
	shell.tagDescription = "new failures"
	shell.tagColor = "#123456"
	shell.tagParentID = "tag-1"
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("Save tag"); err != nil {
		t.Fatalf("click save: %v", err)
	}
	if len(actions.upserts) != 1 {
		t.Fatalf("upserts = %+v", actions.upserts)
	}
	got := actions.upserts[0]
	if got.Name != "regression" || got.Description != "new failures" || got.Color != "#123456" || got.Parent != "tag-1" {
		t.Fatalf("upsert = %+v", got)
	}
}

func TestTagsReadOnlyHidesWrites(t *testing.T) {
	st := tagsReadyState()
	st.Offline = true
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if tt.HasText("New tag") || tt.HasText("Archive \"bug\"") || tt.HasText("Save tag") {
		t.Fatal("read-only tags must not offer writes")
	}
	if !tt.HasText("Read-only") {
		t.Fatalf("read-only hint missing: %v", tt.Texts())
	}
}

func graphReadyState() app.State {
	st := readyState()
	st.Board.Kanban.Select("t1")
	st.TaskGraph = app.TaskGraphState{
		TaskID: "t1",
		Graph: hubclient.TaskGraph{
			TaskID:         "t1",
			Dependencies:   []hubclient.TaskRef{{TaskID: "d1", Title: "Dep one"}},
			Dependents:     []hubclient.TaskRef{{TaskID: "t2", Title: "Ship desktop"}},
			Subtasks:       []hubclient.TaskRef{{TaskID: "s1", Title: "Sub one"}},
			StartAllowed:   false,
			StartReason:    "unfinished dependencies",
			Unfinished:     []hubclient.TaskRef{{TaskID: "d1", Title: "Dep one"}},
			OverrideNeeded: true,
			OverrideToken:  "tok-1",
		},
	}
	return st
}

func TestTaskGraphDrawerRenders(t *testing.T) {
	st := graphReadyState()
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}, graphTaskID: "t1"}
	tt := ui.NewTester(shell.View, 1600, 2200)
	tt.Frame()
	for _, want := range []string{
		"Dependency graph", "Blocked by dependencies", "Dependencies (1)", "Dep one", "Remove dependency \"Dep one\"",
		"Add dependency", "＋ Old work", "Dependents (1)", "Subtasks (1)", "Sub one",
		"Split task", "Start blocked", "Unfinished: · Dep one", "Ignore dependencies and start",
		"Reject review", "Resubmit for review", "Dependencies unfinished",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing graph text %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestDependencyAddAndRemove(t *testing.T) {
	st := graphReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions, graphTaskID: "t1"}
	tt := ui.NewTester(shell.View, 1600, 2200)
	tt.Frame()
	if err := tt.Click("＋ Old work"); err != nil {
		t.Fatalf("click add dependency: %v", err)
	}
	if len(actions.addedDeps) != 1 || actions.addedDeps[0] != [2]string{"t1", "t3"} {
		t.Fatalf("added = %+v", actions.addedDeps)
	}
	if err := tt.Click("Remove dependency \"Dep one\""); err != nil {
		t.Fatalf("click remove dependency: %v", err)
	}
	if len(actions.removedDeps) != 1 || actions.removedDeps[0] != [2]string{"t1", "d1"} {
		t.Fatalf("removed = %+v", actions.removedDeps)
	}
}

func TestReviewRejectAndResubmit(t *testing.T) {
	st := graphReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions, graphTaskID: "t1"}
	shell.reviewNote = "add tests"
	tt := ui.NewTester(shell.View, 1600, 2200)
	tt.Frame()
	clickAt(t, tt, "Reject review")
	if len(actions.rejected) != 1 || actions.rejected[0].Note != "add tests" || actions.rejected[0].TaskID != "t1" {
		t.Fatalf("rejected = %+v", actions.rejected)
	}
	clickAt(t, tt, "Resubmit for review")
	if len(actions.resubmitted) == 0 {
		t.Fatal("resubmit not dispatched")
	}
	if len(actions.resubmitted) != 1 || actions.resubmitted[0] != "t1" {
		t.Fatalf("resubmitted = %+v", actions.resubmitted)
	}
}

func TestStartOverrideDialogUsesNote(t *testing.T) {
	st := graphReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions, graphTaskID: "t1"}
	shell.overrideNote = "known risk"
	tt := ui.NewTester(shell.View, 1600, 2200)
	tt.Frame()
	clickAt(t, tt, "Ignore dependencies and start")
	if len(actions.startOverrides) != 1 || actions.startOverrides[0] != [2]string{"t1", "known risk"} {
		t.Fatalf("override = %+v", actions.startOverrides)
	}
}

func TestDecomposeDraftParsesDependencies(t *testing.T) {
	st := graphReadyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions, graphTaskID: "t1"}
	shell.decomposeOpen = true
	shell.decomposeText = "First\nSecond | 1"
	tt := ui.NewTester(shell.View, 1600, 2200)
	tt.Frame()
	if !tt.HasText("Split into subtasks") {
		t.Fatalf("decompose form missing: %v", tt.Texts())
	}
	clickAt(t, tt, "Create subtasks")
	if len(actions.decomposed) != 1 {
		t.Fatalf("decomposed = %+v", actions.decomposed)
	}
	call := actions.decomposed[0]
	if call.TaskID != "t1" || len(call.Specs) != 2 || call.Specs[0].Title != "First" {
		t.Fatalf("call = %+v", call)
	}
	if len(call.Specs[1].DependsOnIndexes) != 1 || call.Specs[1].DependsOnIndexes[0] != 0 {
		t.Fatalf("deps = %+v", call.Specs[1].DependsOnIndexes)
	}
}

// clickAt clicks a control by its rendered rect. The drawer's lower sections
// sit below the headless surface's default click band, so the checked Click
// helper rejects them even though they lay out and receive events.
func clickAt(t *testing.T, tt *ui.Tester, text string) {
	t.Helper()
	rect, ok := tt.Find(text)
	if !ok {
		t.Fatalf("%q not rendered", text)
	}
	tt.ClickAt(rect.X+rect.W/2, rect.Y+rect.H/2)
	tt.Frame()
}
