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
	addCalls      int
	removeCalls   int
	lastAdd       [2]string
	lastRemove    [2]string
	addErr        error
	removeErr     error
	policy        hubclient.TaggingPolicy
	policyExists  bool
	policyErr     error
	lastPolicy    hubclient.TaggingPolicyInput
	policyCalls   int
	policySaveErr error
	reclassCalls  int
	lastReclassID string
	reclassErr    error
	reclass       hubclient.ReclassifyResult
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

func (f *fakeTagging) AddTaskTag(_ context.Context, _, taskID, tagID, _ string) (hubclient.AddTaskTagResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addCalls++
	f.lastAdd = [2]string{taskID, tagID}
	if f.addErr != nil {
		return hubclient.AddTaskTagResult{}, f.addErr
	}
	name := tagID
	for _, tag := range f.tags {
		if tag.ID == tagID {
			name = tag.Name
			break
		}
	}
	link := hubclient.TaskTag{ID: tagID, Name: name, Source: "TAG_SOURCE_USER"}
	return hubclient.AddTaskTagResult{Tag: link, Created: true}, nil
}

func (f *fakeTagging) RemoveTaskTag(_ context.Context, _, taskID, tagID, _ string) (hubclient.RemoveTaskTagResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls++
	f.lastRemove = [2]string{taskID, tagID}
	if f.removeErr != nil {
		return hubclient.RemoveTaskTagResult{}, f.removeErr
	}
	return hubclient.RemoveTaskTagResult{TaskID: taskID, TagID: tagID, Removed: true}, nil
}

func (f *fakeTagging) GetTaggingPolicy(context.Context, string) (hubclient.TaggingPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.policyErr != nil {
		return hubclient.TaggingPolicy{}, f.policyErr
	}
	return f.policy, nil
}

func (f *fakeTagging) UpsertTaggingPolicy(_ context.Context, in hubclient.TaggingPolicyInput) (hubclient.TaggingPolicyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policyCalls++
	f.lastPolicy = in
	if f.policySaveErr != nil {
		return hubclient.TaggingPolicyResult{}, f.policySaveErr
	}
	policy := f.policy
	policy.WorkspaceID = in.WorkspaceID
	policy.Enabled = in.Enabled
	policy.ClassifyOnCreate = in.ClassifyOnCreate
	policy.ClassifyOnUpdate = in.ClassifyOnUpdate
	policy.AllowNewTagSuggestions = in.AllowNewTagSuggestions
	policy.AutoApply = in.AutoApply
	policy.MinConfidence = in.MinConfidence
	policy.MaxTags = in.MaxTags
	policy.ClassifierKind = in.ClassifierKind
	policy.Strategy = in.Strategy
	policy.CustomInstructions = in.CustomInstructions
	policy.ModelID = in.ModelID
	policy.Version = in.ExpectedVersion + 1
	f.policy = policy
	return hubclient.TaggingPolicyResult{Policy: policy, Created: in.ExpectedVersion == 0}, nil
}

func (f *fakeTagging) ReclassifyTask(_ context.Context, _, taskID string, force bool, _ string) (hubclient.ReclassifyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reclassCalls++
	f.lastReclassID = taskID
	if f.reclassErr != nil {
		return hubclient.ReclassifyResult{}, f.reclassErr
	}
	if f.reclass.RunID != "" {
		return f.reclass, nil
	}
	return hubclient.ReclassifyResult{RunID: "run-1", Queued: true, Status: "queued"}, nil
}

func (f *fakeTagging) setPolicy(policy hubclient.TaggingPolicy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policy = policy
}

func (f *fakeTagging) policyInput() hubclient.TaggingPolicyInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastPolicy
}

func (f *fakeTagging) tagCounts() (add, remove, policy, reclassify int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addCalls, f.removeCalls, f.policyCalls, f.reclassCalls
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
	opts := Options{
		Auth:         &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:        &fakeBoard{snap: boardStateSnapshot()},
		BoardActions: actions,
		Approvals:    &fakeApprovals{},
		Tagging:      tagging,
		Cache:        newFakeCache(),
		Now:          func() time.Time { return time.Unix(1000, 0) },
		Logger:       slog.New(slog.DiscardHandler),
	}
	if graph != nil {
		opts.TaskGraph = graph
	}
	a := New(opts)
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

func TestAddTaskTagOptimisticAndDuplicateGuard(t *testing.T) {
	tagging := &fakeTagging{tags: []hubclient.Tag{{ID: "tag-1", Name: "bug", Color: "#e5484d"}}}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "vocabulary", func() bool { return len(a.State().Tags.Vocabulary) == 1 })

	a.AddTaskTag("t1", "tag-1")
	waitFor(t, "tag add rpc", func() bool {
		add, _, _, _ := tagging.tagCounts()
		return add == 1
	})
	waitFor(t, "card tag", func() bool {
		card := a.State().Board.Kanban.Card("t1")
		return card != nil && len(card.Tags) == 1 && card.Tags[0].Source == "TAG_SOURCE_USER"
	})
	if st := a.State(); st.Tags.Notice == "" {
		t.Fatal("adding a tag should show a notice")
	}

	a.AddTaskTag("t1", "tag-1")
	waitFor(t, "duplicate notice", func() bool { return strings.Contains(a.State().Tags.Notice, "already") })
	if add, _, _, _ := tagging.tagCounts(); add != 1 {
		t.Fatalf("duplicate add must not reach the Hub, calls=%d", add)
	}
}

func TestAddTaskTagRollsBackOnError(t *testing.T) {
	tagging := &fakeTagging{
		tags:   []hubclient.Tag{{ID: "tag-1", Name: "bug"}},
		addErr: errors.New("hub down"),
	}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "vocabulary", func() bool { return len(a.State().Tags.Vocabulary) == 1 })

	a.AddTaskTag("t1", "tag-1")
	waitFor(t, "tag add failure", func() bool {
		add, _, _, _ := tagging.tagCounts()
		return add == 1 && strings.Contains(a.State().Tags.Notice, "failed")
	})
	waitFor(t, "tag rollback", func() bool {
		card := a.State().Board.Kanban.Card("t1")
		return card != nil && len(card.Tags) == 0
	})
}

func TestRemoveTaskTag(t *testing.T) {
	tagging := &fakeTagging{tags: []hubclient.Tag{{ID: "tag-1", Name: "bug"}}}
	a := newTagApp(tagging, nil, &fakeBoardActions{})
	a.SelectTask("t1")
	waitFor(t, "vocabulary", func() bool { return len(a.State().Tags.Vocabulary) == 1 })
	a.AddTaskTag("t1", "tag-1")
	waitFor(t, "tag added", func() bool {
		card := a.State().Board.Kanban.Card("t1")
		return card != nil && len(card.Tags) == 1
	})

	a.RemoveTaskTag("t1", "tag-1")
	waitFor(t, "tag remove rpc", func() bool {
		_, remove, _, _ := tagging.tagCounts()
		return remove == 1
	})
	waitFor(t, "card tag removed", func() bool {
		card := a.State().Board.Kanban.Card("t1")
		return card != nil && len(card.Tags) == 0
	})
}

func newPolicyApp(tagging *fakeTagging) *App {
	a := New(Options{
		Auth:      &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:     &fakeBoard{snap: boardStateSnapshot()},
		Approvals: &fakeApprovals{},
		Tagging:   tagging,
		Cache:     newFakeCache(),
		Now:       func() time.Time { return time.Unix(1000, 0) },
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		panic(err)
	}
	return a
}

func TestRefreshAndSaveTaggingPolicyPreservesModel(t *testing.T) {
	tagging := &fakeTagging{policy: hubclient.TaggingPolicy{
		ID: "pol-1", WorkspaceID: "ws-1", Enabled: true, ClassifyOnCreate: true,
		MinConfidence: "0.700", MaxTags: 4, ModelID: "model-1", ModelProviderID: "provider-1",
		ClassifierKind: "llm_structured", Strategy: "json_multi_label", Version: 3,
	}}
	a := newPolicyApp(tagging)
	a.RefreshTaggingPolicy()
	waitFor(t, "policy loaded", func() bool {
		st := a.State().Tags.Policy
		return st.Exists && st.Policy.Version == 3
	})
	if !a.State().PolicyReady() {
		t.Fatal("policy with model should be ready for reclassify")
	}

	a.SaveTaggingPolicy(hubclient.TaggingPolicyInput{
		Enabled: true, ClassifyOnCreate: true, ClassifyOnUpdate: true,
		AllowNewTagSuggestions: true, AutoApply: true,
		MinConfidence: "0.65", MaxTags: 6,
	})
	waitFor(t, "policy save", func() bool {
		_, _, policy, _ := tagging.tagCounts()
		return policy == 1
	})
	in := tagging.policyInput()
	if in.ExpectedVersion != 3 || in.MinConfidence != "0.650" || in.MaxTags != 6 {
		t.Fatalf("policy input = %+v", in)
	}
	if in.ModelID != "model-1" || in.ModelProviderID != "provider-1" {
		t.Fatalf("model binding was not preserved: %+v", in)
	}
	waitFor(t, "policy saved notice", func() bool {
		return strings.Contains(a.State().Tags.Policy.Notice, "version 4")
	})
}

func TestSaveTaggingPolicyConflictReloads(t *testing.T) {
	tagging := &fakeTagging{
		policy:        hubclient.TaggingPolicy{ID: "pol-1", WorkspaceID: "ws-1", Enabled: true, ModelID: "model-1", Version: 2},
		policySaveErr: connect.NewError(connect.CodeAborted, errors.New("stale")),
	}
	a := newPolicyApp(tagging)
	a.RefreshTaggingPolicy()
	waitFor(t, "policy loaded", func() bool { return a.State().Tags.Policy.Exists })

	a.SaveTaggingPolicy(hubclient.TaggingPolicyInput{Enabled: true, MinConfidence: "0.600", MaxTags: 5})
	waitFor(t, "conflict notice", func() bool {
		return strings.Contains(a.State().Tags.Policy.Notice, "changed elsewhere")
	})
}

func TestReclassifyRequiresReadyPolicy(t *testing.T) {
	tagging := &fakeTagging{}
	a := newPolicyApp(tagging)
	a.SelectTask("t1")
	a.ReclassifyTask("t1")
	if st := a.State(); !strings.Contains(st.TaskGraph.Notice, "enabled policy") {
		t.Fatalf("notice = %q", st.TaskGraph.Notice)
	}
	if _, _, _, calls := tagging.tagCounts(); calls != 0 {
		t.Fatalf("reclassify must not reach the Hub without a policy, calls=%d", calls)
	}

	tagging.setPolicy(hubclient.TaggingPolicy{ID: "pol-1", WorkspaceID: "ws-1", Enabled: true, ModelID: "model-1", Version: 1})
	a.RefreshTaggingPolicy()
	waitFor(t, "policy ready", func() bool { return a.State().PolicyReady() })
	a.ReclassifyTask("t1")
	waitFor(t, "reclassify call", func() bool {
		_, _, _, calls := tagging.tagCounts()
		return calls == 1
	})
	waitFor(t, "queued notice", func() bool {
		return strings.Contains(a.State().TaskGraph.Notice, "queued")
	})
}
