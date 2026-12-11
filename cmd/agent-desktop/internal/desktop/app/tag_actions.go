package app

import (
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// RefreshTagsAsync reloads the suggestion inbox and the vocabulary. The two
// reads share a bounded context; failures keep the last successful data and
// surface as Tags.Err instead of flipping the whole app offline.
func (a *App) RefreshTagsAsync() {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	a.mu.Lock()
	offline := a.state.Offline
	includeArchived := a.state.Tags.IncludeArchived
	a.mu.Unlock()
	if offline {
		a.update(func(s *State) { s.Tags.Err = i18n.T("tags.notice.offline") })
		return
	}
	a.update(func(s *State) { s.Tags.Loading = true })
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		suggestions, err := a.tagging.ListTagSuggestions(ctx, workspaceID, "")
		if err != nil {
			a.applyTagsError(err)
			return
		}
		vocabulary, err := a.tagging.ListTags(ctx, workspaceID, includeArchived)
		if err != nil {
			a.applyTagsError(err)
			return
		}
		a.update(func(s *State) {
			s.Tags.Suggestions = suggestions
			s.Tags.Vocabulary = vocabulary
			s.Tags.Loading = false
			s.Tags.Source = SourceLive
			s.Tags.LoadedAt = a.now()
			s.Tags.Err = ""
		})
		a.loadTaggingPolicy(workspaceID)
	}()
}

// refreshTagsQuiet reloads only the vocabulary, used after board tag events.
func (a *App) refreshTagsQuiet() {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	a.mu.Lock()
	offline := a.state.Offline
	includeArchived := a.state.Tags.IncludeArchived
	a.mu.Unlock()
	if offline {
		return
	}
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		suggestions, err := a.tagging.ListTagSuggestions(ctx, workspaceID, "")
		if err != nil {
			return
		}
		vocabulary, err := a.tagging.ListTags(ctx, workspaceID, includeArchived)
		if err != nil {
			return
		}
		a.update(func(s *State) {
			s.Tags.Suggestions = suggestions
			s.Tags.Vocabulary = vocabulary
			s.Tags.Source = SourceLive
			s.Tags.LoadedAt = a.now()
			s.Tags.Err = ""
		})
		a.loadTaggingPolicy(workspaceID)
	}()
}

func (a *App) applyTagsError(err error) {
	a.update(func(s *State) {
		s.Tags.Loading = false
		s.Tags.Err = describeActionError(err)
	})
	a.logger.Warn("tag refresh failed", "err", err)
}

// AcceptTagSuggestion applies one proposal, removes it from the inbox and
// refreshes the board so the new chip shows up.
func (a *App) AcceptTagSuggestion(suggestion hubclient.TagSuggestion) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	a.mu.Lock()
	readOnly := a.state.TagsReadOnly()
	a.mu.Unlock()
	if workspaceID == "" || readOnly {
		a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.readOnlyApply") })
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.tagging.AcceptTagSuggestion(ctx, workspaceID, suggestion.TaskID, suggestion.ClassifierRunID, suggestion.TagID, suggestion.ProposedName, key)
		if err != nil {
			a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.applyFailed", describeActionError(err)) })
			a.logger.Warn("accept tag suggestion failed", "task", suggestion.TaskID, "err", err)
			return
		}
		a.update(func(s *State) {
			s.Tags.Suggestions = removeSuggestion(s.Tags.Suggestions, suggestion)
			s.Tags.Notice = i18n.T("tags.notice.applied", firstNonEmpty(res.TagName, suggestion.DisplayName()))
		})
		if res.TagCreated {
			a.refreshTagsQuiet()
		}
		a.RefreshBoard()
	}()
}

// DismissTagSuggestion records a dismissal for an existing vocabulary tag or a
// proposed-name draft. The caller may gate on TagSuggestion.CanDismiss, but the
// guard below keeps a malformed target from reaching the Hub.
func (a *App) DismissTagSuggestion(suggestion hubclient.TagSuggestion) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	a.mu.Lock()
	readOnly := a.state.TagsReadOnly()
	a.mu.Unlock()
	if workspaceID == "" || readOnly {
		a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.readOnlyDismiss") })
		return
	}
	if !suggestion.CanDismiss() {
		a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.missingName") })
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.tagging.DismissTagSuggestion(ctx, workspaceID, suggestion.TaskID, suggestion.TagID, suggestion.ProposedName, suggestion.ClassifierRunID, "", key)
		if err != nil {
			a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.dismissFailed", describeActionError(err)) })
			return
		}
		a.update(func(s *State) {
			s.Tags.Suggestions = removeSuggestion(s.Tags.Suggestions, suggestion)
			if res.ClassifierLinkRemoved {
				s.Tags.Notice = i18n.T("tags.notice.dismissedRemoved")
			} else {
				s.Tags.Notice = i18n.T("tags.notice.dismissed")
			}
		})
		a.RefreshBoard()
	}()
}

// SelectTag marks one vocabulary tag as the edit target (empty clears it).
func (a *App) SelectTag(tagID string) {
	a.update(func(s *State) { s.Tags.Selected = tagID })
}

// ToggleTagsArchived flips whether archived tags are listed.
func (a *App) ToggleTagsArchived() {
	a.update(func(s *State) { s.Tags.IncludeArchived = !s.Tags.IncludeArchived })
	a.RefreshTagsAsync()
}

// UpsertTag creates or updates a vocabulary tag. An empty tagID creates.
func (a *App) UpsertTag(tagID, name, description, color, parentTagID string) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	a.mu.Lock()
	readOnly := a.state.TagsReadOnly()
	a.mu.Unlock()
	if workspaceID == "" || readOnly {
		a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.readOnlyVocabulary") })
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.nameRequired") })
		return
	}
	in := hubclient.UpsertTagInput{
		WorkspaceID:    workspaceID,
		TagID:          tagID,
		Name:           name,
		Description:    description,
		Color:          color,
		ParentTagID:    parentTagID,
		IdempotencyKey: newIdempotencyKey(),
	}
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.tagging.UpsertTag(ctx, in)
		if err != nil {
			a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.saveFailed", describeActionError(err)) })
			return
		}
		a.update(func(s *State) {
			s.Tags.Vocabulary = upsertTag(s.Tags.Vocabulary, res.Tag)
			s.Tags.Selected = res.Tag.ID
			if res.Created {
				s.Tags.Notice = i18n.T("tags.notice.created", res.Tag.Name)
			} else {
				s.Tags.Notice = i18n.T("tags.notice.updated", res.Tag.Name)
			}
		})
		a.RefreshBoard()
	}()
}

// ArchiveTag archives or restores a tag.
func (a *App) ArchiveTag(tagID string, archive bool) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	a.mu.Lock()
	readOnly := a.state.TagsReadOnly()
	a.mu.Unlock()
	if workspaceID == "" || readOnly {
		a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.readOnlyArchive") })
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		tag, err := a.tagging.ArchiveTag(ctx, workspaceID, tagID, archive, key)
		if err != nil {
			a.update(func(s *State) { s.Tags.Notice = i18n.T("tags.notice.archiveFailed", describeActionError(err)) })
			return
		}
		a.update(func(s *State) {
			s.Tags.Vocabulary = upsertTag(s.Tags.Vocabulary, tag)
			if tag.Archived && !s.Tags.IncludeArchived {
				// Archived tags are hidden unless the filter includes them.
				s.Tags.Vocabulary = removeTag(s.Tags.Vocabulary, tag.ID)
			}
			if archive {
				s.Tags.Notice = i18n.T("tags.notice.archived")
			} else {
				s.Tags.Notice = i18n.T("tags.notice.restored")
			}
		})
		a.RefreshBoard()
	}()
}

// describeActionError renders a tag/graph failure for banners.
func describeActionError(err error) string {
	if err == nil {
		return ""
	}
	if hubclient.IsPermissionDenied(err) {
		return i18n.T("error.policy")
	}
	if hubclient.IsOfflineError(err) {
		return i18n.T("error.network")
	}
	return hubclient.DescribeError(err)
}

func removeSuggestion(list []hubclient.TagSuggestion, target hubclient.TagSuggestion) []hubclient.TagSuggestion {
	out := list[:0]
	for _, s := range list {
		if s.TaskID == target.TaskID && s.ClassifierRunID == target.ClassifierRunID && s.TagID == target.TagID && s.ProposedName == target.ProposedName {
			continue
		}
		out = append(out, s)
	}
	return out
}

func upsertTag(list []hubclient.Tag, tag hubclient.Tag) []hubclient.Tag {
	if tag.ID == "" {
		return list
	}
	for i := range list {
		if list[i].ID == tag.ID {
			list[i] = tag
			return list
		}
	}
	return append(list, tag)
}

func removeTag(list []hubclient.Tag, tagID string) []hubclient.Tag {
	out := list[:0]
	for _, tag := range list {
		if tag.ID == tagID {
			continue
		}
		out = append(out, tag)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
