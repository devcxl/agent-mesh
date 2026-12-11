package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// tagsView renders the tag review surface (issue #20): the classifier
// suggestion inbox on the left and the workspace vocabulary manager on the
// right. Writes are disabled whenever the app is offline or cache-backed.
func (s *Shell) tagsView(c *ui.Context, st app.State) {
	if st.CurrentWorkspace == "" {
		emptyPanel(c, i18n.T("tags.emptyWorkspace"))
		return
	}
	t := c.Theme()
	tags := st.Tags
	readOnly := st.TagsReadOnly()
	ui.Column(c).Grow(1).FillHeight().Gap(10).Children(func() {
		s.tagsToolbar(c, tags)
		if readOnly {
			ui.Box(c).Padding(6, 10).Radius(6).Background(t.Surface).Children(func() {
				ui.Text(c, i18n.T("tags.readOnly")).FontSize(11).TextColor(t.Warning).Wrap()
			})
		}
		if tags.Err != "" {
			ui.Text(c, tags.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if tags.Notice != "" {
			ui.Text(c, tags.Notice).FontSize(11).TextColor(noticeColor(tags.Notice, t)).Wrap()
		}
		s.policyPanel(c, st, readOnly)
		ui.Row(c).Grow(1).FillWidth().Gap(12).Children(func() {
			s.suggestionInbox(c, tags, readOnly)
			s.vocabularyManager(c, st, tags, readOnly)
		})
	})
}

func (s *Shell) tagsToolbar(c *ui.Context, tags app.TagsState) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, i18n.T("tags.title")).FontSize(14).Bold()
		ui.Text(c, sourceLabel(tags.Source)).FontSize(11).TextColor(t.TextMuted)
		ui.Text(c, i18n.T("tags.count", i18n.FormatNumber(int64(len(tags.Suggestions))), i18n.FormatNumber(int64(len(tags.Vocabulary))))).FontSize(11).TextColor(t.TextMuted)
		ui.Box(c).Grow(1)
		ui.Button(c, i18n.T("tags.refresh")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshTags()
			}
		})
	})
}

func (s *Shell) suggestionInbox(c *ui.Context, tags app.TagsState, readOnly bool) {
	t := c.Theme()
	ui.Column(c).Width(440).FillHeight().Padding(10).Gap(8).
		Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).FillWidth().Gap(6).Children(func() {
			ui.Text(c, i18n.T("tags.inbox")).FontSize(12).Bold()
			ui.Box(c).Grow(1)
			ui.Text(c, i18n.T("tags.pending", i18n.FormatNumber(int64(len(tags.Suggestions))))).FontSize(10).TextColor(t.TextMuted)
		})
		ui.Text(c, i18n.T("tags.inboxHelp")).
			FontSize(10).TextColor(t.TextMuted).Wrap()
		ui.Divider(c)
		if len(tags.Suggestions) == 0 {
			ui.Text(c, i18n.T("tags.emptySuggestions")).FontSize(11).TextColor(t.TextMuted)
			return
		}
		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(8).Children(func() {
				for _, suggestion := range tags.Suggestions {
					s.suggestionCard(c, suggestion, readOnly)
				}
			})
		})
	})
}

func (s *Shell) suggestionCard(c *ui.Context, suggestion hubclient.TagSuggestion, readOnly bool) {
	t := c.Theme()
	name := suggestion.DisplayName()
	ui.Box(c).FillWidth().Padding(8).Radius(6).Background(t.Background).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				title := suggestion.TaskTitle
				if title == "" {
					title = shortID(suggestion.TaskID)
				}
				ui.Text(c, title).FontSize(12).Bold().Grow(1)
				tagChip(c, hubclient.TaskTag{ID: suggestion.TagID, Name: name})
				if suggestion.TagID == "" {
					ui.Text(c, i18n.T("tags.newTag")).FontSize(8).TextColor(t.TextMuted)
				}
			})
			meta := i18n.T("tags.confidence", suggestion.Confidence)
			if suggestion.Confidence == "" {
				meta = i18n.T("tags.confidenceUnknown")
			}
			if suggestion.Reason != "" {
				meta += " · " + suggestion.Reason
			}
			ui.Text(c, meta).FontSize(10).TextColor(t.TextMuted).Wrap()
			if readOnly {
				ui.Text(c, i18n.T("tags.readOnlyShort")).FontSize(9).TextColor(t.TextMuted)
				return
			}
			ui.Row(c).Gap(6).Children(func() {
				apply := ui.PrimaryButton(c, i18n.T("tags.apply", name)).Disabled(readOnly)
				apply.OnClick(func() {
					if s.Actions == nil {
						return
					}
					s.Actions.AcceptTagSuggestion(suggestion.TaskID, suggestion.ClassifierRunID, suggestion.TagID, suggestion.ProposedName)
				})
				if suggestion.CanDismiss() {
					ui.Button(c, i18n.T("tags.dismiss", name)).Disabled(readOnly).OnClick(func() {
						if s.Actions != nil {
							s.Actions.DismissTagSuggestion(suggestion.TaskID, suggestion.ClassifierRunID, suggestion.TagID, suggestion.ProposedName)
						}
					})
				}
			})
		})
	})
}

func (s *Shell) vocabularyManager(c *ui.Context, st app.State, tags app.TagsState, readOnly bool) {
	t := c.Theme()
	ui.Column(c).Grow(1).FillHeight().Padding(10).Gap(8).
		Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("tags.vocabulary")).FontSize(12).Bold()
			ui.Box(c).Grow(1)
			archivedLabel := i18n.T("tags.showArchived")
			if tags.IncludeArchived {
				archivedLabel = i18n.T("tags.hideArchived")
			}
			ui.Button(c, archivedLabel).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ToggleTagsArchived()
				}
			})
			if !readOnly {
				ui.Button(c, i18n.T("tags.create")).OnClick(func() {
					s.resetTagForm("")
				})
			}
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("tags.filter")).FontSize(10).TextColor(t.TextMuted)
			ui.TextInput(c, &s.tagFilter).Placeholder(i18n.T("tags.filterPlaceholder")).Width(200)
		})
		if len(tags.Vocabulary) == 0 {
			ui.Text(c, i18n.T("tags.empty")).FontSize(11).TextColor(t.TextMuted)
		} else {
			query := s.tagFilter
			if query == "" {
				query = tags.Filter
			}
			visible := filterTags(tags.Vocabulary, query)
			if len(visible) == 0 {
				ui.Text(c, i18n.T("tags.noMatch")).FontSize(11).TextColor(t.TextMuted)
			}
			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).Gap(6).Children(func() {
					for _, tag := range visible {
						s.vocabularyRow(c, tags, tag, readOnly)
					}
				})
			})
		}
		if !readOnly {
			s.tagForm(c, tags, readOnly)
		}
	})
}

func (s *Shell) vocabularyRow(c *ui.Context, tags app.TagsState, tag hubclient.Tag, readOnly bool) {
	t := c.Theme()
	selected := s.tagEditingID == tag.ID
	box := ui.Box(c).FillWidth().Padding(6, 8).Radius(6).Background(t.Background)
	if selected {
		box.Border(1, t.Accent)
	} else {
		box.Border(1, t.Border)
	}
	box.Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				tagChip(c, hubclient.TaskTag{ID: tag.ID, Name: tag.Name, Color: tag.Color})
				if tag.Archived {
					ui.Text(c, i18n.T("tags.archived")).FontSize(9).TextColor(t.Warning)
				}
				ui.Box(c).Grow(1)
				if !readOnly {
					ui.Button(c, i18n.T("tags.edit", tag.Name)).OnClick(func() {
						s.resetTagForm(tag.ID)
						s.tagName = tag.Name
						s.tagDescription = tag.Description
						s.tagColor = tag.Color
						s.tagParentID = tag.ParentTagID
						if s.Actions != nil {
							s.Actions.SelectTag(tag.ID)
						}
					})
					archiveLabel := i18n.T("tags.archive", tag.Name)
					if tag.Archived {
						archiveLabel = i18n.T("tags.restore", tag.Name)
					}
					ui.Button(c, archiveLabel).OnClick(func() {
						if s.Actions != nil {
							s.Actions.ArchiveTag(tag.ID, !tag.Archived)
						}
					})
				}
			})
			if tag.Description != "" {
				ui.Text(c, tag.Description).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			if parent := tagName(tags.Vocabulary, tag.ParentTagID); parent != "" {
				ui.Text(c, i18n.T("tags.parent", parent)).FontSize(9).TextColor(t.TextMuted)
			}
		})
	})
}

func (s *Shell) tagForm(c *ui.Context, tags app.TagsState, readOnly bool) {
	t := c.Theme()
	title := i18n.T("tags.form.create")
	if s.tagEditingID != "" {
		title = i18n.T("tags.form.edit")
	}
	ui.Divider(c)
	ui.Column(c).Gap(6).Children(func() {
		ui.Row(c).Gap(6).Children(func() {
			ui.Text(c, title).FontSize(12).Bold()
			ui.Box(c).Grow(1)
			if s.tagEditingID != "" {
				ui.Button(c, i18n.T("tags.form.clear")).OnClick(func() { s.resetTagForm("") })
			}
		})
		ui.Field(c, i18n.T("tags.form.name"), func() {
			ui.TextInput(c, &s.tagName).Placeholder(i18n.T("tags.form.namePlaceholder")).Width(280)
		})
		ui.Field(c, i18n.T("tags.form.description"), func() {
			ui.TextInput(c, &s.tagDescription).Placeholder(i18n.T("tags.form.descriptionPlaceholder")).Width(400)
		})
		ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Children(func() {
				ui.Text(c, i18n.T("tags.form.color")).FontSize(10).TextColor(t.TextMuted)
				ui.TextInput(c, &s.tagColor).Placeholder(i18n.T("tags.form.colorPlaceholder")).Width(120)
			})
			if parsed, ok := parseTagColor(s.tagColor); ok {
				ui.Text(c, i18n.T("tags.form.preview")).FontSize(10).Padding(2, 6).Radius(4).
					Background(parsed).TextColor(contrastOn(parsed))
			} else {
				ui.Text(c, i18n.T("tags.form.colorInvalid")).FontSize(9).TextColor(t.TextMuted)
			}
		})
		ui.Text(c, i18n.T("tags.form.parent")).FontSize(10).TextColor(t.TextMuted)
		ui.Row(c).Gap(4).Wrap().Children(func() {
			noneSelected := s.tagParentID == ""
			none := ui.Box(c).Padding(2, 7).Radius(9).Background(t.Background).Border(1, t.Border).
				OnClick(func() { s.tagParentID = "" })
			if noneSelected {
				none.Background(t.Accent)
			}
			none.Children(func() {
				color := t.TextMuted
				if noneSelected {
					color = t.AccentText
				}
				ui.Text(c, i18n.T("tags.form.none")).FontSize(10).TextColor(color)
			})
			for _, parent := range tags.Vocabulary {
				if parent.ID == s.tagEditingID || parent.Archived {
					continue
				}
				id := parent.ID
				active := s.tagParentID == id
				chip := ui.Box(c).Padding(2, 7).Radius(9).Background(t.Background).Border(1, t.Border).
					OnClick(func() { s.tagParentID = id })
				if active {
					chip.Background(t.Accent)
				}
				chip.Children(func() {
					color := t.TextMuted
					if active {
						color = t.AccentText
					}
					ui.Text(c, parent.Name).FontSize(10).TextColor(color)
				})
			}
		})
		ui.Row(c).Gap(8).Children(func() {
			save := ui.PrimaryButton(c, i18n.T("tags.form.save")).Disabled(readOnly || strings.TrimSpace(s.tagName) == "")
			save.OnClick(func() {
				if s.Actions == nil {
					return
				}
				s.Actions.UpsertTag(s.tagEditingID, s.tagName, s.tagDescription, s.tagColor, s.tagParentID)
				s.resetTagForm("")
			})
			ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.resetTagForm("") })
		})
	})
}

func (s *Shell) resetTagForm(tagID string) {
	s.tagEditingID = tagID
	s.tagName = ""
	s.tagDescription = ""
	s.tagColor = ""
	s.tagParentID = ""
}

func filterTags(tags []hubclient.Tag, query string) []hubclient.Tag {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return tags
	}
	out := make([]hubclient.Tag, 0, len(tags))
	for _, tag := range tags {
		if strings.Contains(strings.ToLower(tag.Name), query) || strings.Contains(strings.ToLower(tag.Description), query) {
			out = append(out, tag)
		}
	}
	return out
}

func tagName(tags []hubclient.Tag, id string) string {
	if id == "" {
		return ""
	}
	for _, tag := range tags {
		if tag.ID == id {
			return tag.Name
		}
	}
	return shortID(id)
}
