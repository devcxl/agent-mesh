package app

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeTagging struct {
	mu                  sync.Mutex
	suggestions         []hubclient.TagSuggestion
	tags                []hubclient.Tag
	listErr             error
	acceptErr           error
	dismissErr          error
	upsertErr           error
	archiveErr          error
	acceptCalls         int
	dismissCalls        int
	upsertCalls         int
	archiveCalls        int
	lastAccept          string
	lastDismiss         string
	lastDismissProposed string
	lastUpsert          hubclient.UpsertTagInput
	lastArchive         struct {
		ID      string
		Archive bool
	}
}

func (f *fakeTagging) ListTagSuggestions(context.Context, string, string) ([]hubclient.TagSuggestion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]hubclient.TagSuggestion(nil), f.suggestions...), nil
}

func (f *fakeTagging) AcceptTagSuggestion(_ context.Context, _, _, _, tagID, proposedName, _ string) (hubclient.SuggestionAcceptResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acceptCalls++
	f.lastAccept = tagID
	if f.acceptErr != nil {
		return hubclient.SuggestionAcceptResult{}, f.acceptErr
	}
	f.suggestions = dropFakeSuggestion(f.suggestions, tagID, proposedName)
	return hubclient.SuggestionAcceptResult{
		TaskID: "t1", TagID: "tag-1", TagName: "bug", TagCreated: true,
		Tag: hubclient.Tag{ID: "tag-1", Name: "bug"},
	}, nil
}

func (f *fakeTagging) DismissTagSuggestion(_ context.Context, _, _, tagID, proposedName, _, _, _ string) (hubclient.SuggestionDismissResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dismissCalls++
	f.lastDismiss = tagID
	f.lastDismissProposed = proposedName
	if f.dismissErr != nil {
		return hubclient.SuggestionDismissResult{}, f.dismissErr
	}
	f.suggestions = dropFakeSuggestion(f.suggestions, tagID, proposedName)
	return hubclient.SuggestionDismissResult{Dismissed: true, ClassifierLinkRemoved: tagID != ""}, nil
}

func (f *fakeTagging) ListTags(context.Context, string, bool) ([]hubclient.Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]hubclient.Tag(nil), f.tags...), nil
}

func (f *fakeTagging) UpsertTag(_ context.Context, in hubclient.UpsertTagInput) (hubclient.UpsertTagResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertCalls++
	f.lastUpsert = in
	if f.upsertErr != nil {
		return hubclient.UpsertTagResult{}, f.upsertErr
	}
	return hubclient.UpsertTagResult{Tag: hubclient.Tag{ID: firstNonEmpty(in.TagID, "tag-new"), Name: in.Name, Color: in.Color}, Created: in.TagID == ""}, nil
}

func (f *fakeTagging) ArchiveTag(_ context.Context, _, tagID string, archive bool, _ string) (hubclient.Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archiveCalls++
	f.lastArchive.ID, f.lastArchive.Archive = tagID, archive
	if f.archiveErr != nil {
		return hubclient.Tag{}, f.archiveErr
	}
	return hubclient.Tag{ID: tagID, Name: "bug", Archived: archive}, nil
}

func dropFakeSuggestion(list []hubclient.TagSuggestion, tagID, proposedName string) []hubclient.TagSuggestion {
	out := list[:0]
	for _, s := range list {
		if (tagID != "" && s.TagID == tagID) || (proposedName != "" && strings.EqualFold(s.ProposedName, proposedName)) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func (f *fakeTagging) acceptedTag() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastAccept
}

func (f *fakeTagging) dismissedTag() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastDismiss
}

func (f *fakeTagging) dismissedProposed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastDismissProposed
}

func (f *fakeTagging) upsertInput() hubclient.UpsertTagInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastUpsert
}

func (f *fakeTagging) archiveCall() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastArchive.ID, f.lastArchive.Archive
}

func (f *fakeTagging) setArchivedTag(tagID string, archived bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.tags {
		if f.tags[i].ID == tagID {
			f.tags[i].Archived = archived
			return
		}
	}
	f.tags = append(f.tags, hubclient.Tag{ID: tagID, Name: "bug", Archived: archived})
}

func (f *fakeTagging) counts() (accept, dismiss, upsert, archive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acceptCalls, f.dismissCalls, f.upsertCalls, f.archiveCalls
}

func newTagApp(tagging *fakeTagging, graph *fakeTaskGraph, actions *fakeBoardActions) *App {
	a := New(Options{
		Auth:         &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:        &fakeBoard{snap: boardStateSnapshot()},
		BoardActions: actions,
		Approvals:    &fakeApprovals{},
		Tagging:      tagging,
		TaskGraph:    graph,
		Cache:        newFakeCache(),
		Now:          func() time.Time { return time.Unix(1000, 0) },
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		panic(err)
	}
	return a
}

func TestRefreshTagsAsyncLoadsInboxAndVocabulary(t *testing.T) {
	tagging := &fakeTagging{
		suggestions: []hubclient.TagSuggestion{{TaskID: "t1", ClassifierRunID: "run-1", TagID: "tag-1", TagName: "bug", Confidence: "0.900"}},
		tags:        []hubclient.Tag{{ID: "tag-1", Name: "bug"}, {ID: "tag-2", Name: "old", Archived: true}},
	}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.SetTab(TabTags)
	waitFor(t, "tags loaded", func() bool {
		st := a.State()
		return st.Tags.Source == SourceLive && len(st.Tags.Suggestions) == 1 && len(st.Tags.Vocabulary) == 2
	})
	if st := a.State(); st.TagsReadOnly() {
		t.Fatal("live tags must be writable")
	}
}

func TestAcceptTagSuggestionRemovesAndRefreshesBoard(t *testing.T) {
	tagging := &fakeTagging{
		suggestions: []hubclient.TagSuggestion{{TaskID: "t1", ClassifierRunID: "run-1", TagID: "tag-1", TagName: "bug"}},
	}
	board := &fakeBoard{snap: boardStateSnapshot()}
	a := New(Options{
		Auth:         &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:        board,
		BoardActions: &fakeBoardActions{},
		Approvals:    &fakeApprovals{},
		Tagging:      tagging,
		Cache:        newFakeCache(),
		Now:          func() time.Time { return time.Unix(1000, 0) },
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.RefreshTagsAsync()
	waitFor(t, "seeded", func() bool { return len(a.State().Tags.Suggestions) == 1 })
	before := board.callCount()
	a.AcceptTagSuggestion(hubclient.TagSuggestion{TaskID: "t1", ClassifierRunID: "run-1", TagID: "tag-1", TagName: "bug"})
	waitFor(t, "suggestion removed", func() bool { return len(a.State().Tags.Suggestions) == 0 })
	waitFor(t, "board refreshed", func() bool { return board.callCount() > before })
	if got := tagging.acceptedTag(); got != "tag-1" {
		t.Fatalf("accepted tag = %q", got)
	}
	if notice := a.State().Tags.Notice; notice == "" {
		t.Fatal("expected success notice")
	}
}

func TestAcceptTagSuggestionOfflineIsGuarded(t *testing.T) {
	tagging := &fakeTagging{}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.update(func(s *State) { s.Offline = true })
	a.AcceptTagSuggestion(hubclient.TagSuggestion{TaskID: "t1", TagID: "tag-1"})
	if accept, _, _, _ := tagging.counts(); accept != 0 {
		t.Fatalf("offline accept calls = %d", accept)
	}
	if a.State().Tags.Notice == "" {
		t.Fatal("expected read-only notice")
	}
}

func TestDismissTagSuggestion(t *testing.T) {
	tagging := &fakeTagging{
		suggestions: []hubclient.TagSuggestion{{TaskID: "t1", ClassifierRunID: "run-1", TagID: "tag-1"}},
	}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.RefreshTagsAsync()
	waitFor(t, "seeded", func() bool { return len(a.State().Tags.Suggestions) == 1 })
	a.DismissTagSuggestion(hubclient.TagSuggestion{TaskID: "t1", ClassifierRunID: "run-1", TagID: "tag-1"})
	waitFor(t, "dismissed", func() bool { return len(a.State().Tags.Suggestions) == 0 })
	if got := tagging.dismissedTag(); got != "tag-1" {
		t.Fatalf("dismissed tag = %q", got)
	}
}

func TestDismissProposedSuggestionCallsHub(t *testing.T) {
	tagging := &fakeTagging{
		suggestions: []hubclient.TagSuggestion{{TaskID: "t1", ClassifierRunID: "run-1", ProposedName: "release"}},
	}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.RefreshTagsAsync()
	waitFor(t, "seeded", func() bool { return len(a.State().Tags.Suggestions) == 1 })
	a.DismissTagSuggestion(hubclient.TagSuggestion{TaskID: "t1", ClassifierRunID: "run-1", ProposedName: "release"})
	waitFor(t, "dismissed", func() bool { return len(a.State().Tags.Suggestions) == 0 })
	if _, dismiss, _, _ := tagging.counts(); dismiss != 1 {
		t.Fatalf("dismiss calls = %d", dismiss)
	}
	if got := tagging.dismissedProposed(); got != "release" {
		t.Fatalf("dismissed proposed name = %q", got)
	}
	if got := a.State().Tags.Notice; got == "" {
		t.Fatal("expected dismissal notice")
	}
}

func TestUpsertAndArchiveTag(t *testing.T) {
	tagging := &fakeTagging{}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.UpsertTag("", "bug", "defects", "#e5484d", "")
	waitFor(t, "tag created", func() bool { return len(a.State().Tags.Vocabulary) == 1 })
	if in := tagging.upsertInput(); in.Name != "bug" || in.Color != "#e5484d" {
		t.Fatalf("upsert input = %+v", in)
	}
	createdID := a.State().Tags.Vocabulary[0].ID
	a.ArchiveTag(createdID, true)
	waitFor(t, "archived tag hidden by default", func() bool {
		return len(a.State().Tags.Vocabulary) == 0
	})
	if id, archive := tagging.archiveCall(); id != createdID || !archive {
		t.Fatalf("archive call = %s archive=%v", id, archive)
	}

	// Archived tags stay visible when the filter explicitly includes them.
	tagging.setArchivedTag(createdID, true)
	a.update(func(s *State) { s.Tags.IncludeArchived = true })
	a.ArchiveTag(createdID, true)
	waitFor(t, "archived tag listed", func() bool {
		list := a.State().Tags.Vocabulary
		return len(list) == 1 && list[0].Archived
	})

	// Restoring a tag keeps it in the default (hide archived) list.
	tagging.setArchivedTag(createdID, false)
	a.update(func(s *State) { s.Tags.IncludeArchived = false })
	a.ArchiveTag(createdID, false)
	waitFor(t, "restored tag visible", func() bool {
		list := a.State().Tags.Vocabulary
		return len(list) == 1 && !list[0].Archived
	})
}

func TestUpsertTagRejectsEmptyName(t *testing.T) {
	tagging := &fakeTagging{}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.UpsertTag("", "   ", "", "", "")
	if _, _, upserts, _ := tagging.counts(); upserts != 0 {
		t.Fatalf("upsert calls = %d", upserts)
	}
}

func TestTagPermissionDeniedRendersFriendlyNotice(t *testing.T) {
	tagging := &fakeTagging{acceptErr: connect.NewError(connect.CodePermissionDenied, errors.New("denied"))}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.AcceptTagSuggestion(hubclient.TagSuggestion{TaskID: "t1", TagID: "tag-1"})
	waitFor(t, "notice", func() bool {
		n := a.State().Tags.Notice
		return n == "Applying the suggestion failed: The workspace policy rejected this action"
	})
}
