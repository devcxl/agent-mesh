package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// tagsView renders the tag review surface (issue #20): the classifier
// suggestion inbox on the left and the workspace vocabulary manager on the
// right. Writes are disabled whenever the app is offline or cache-backed.
func (s *Shell) tagsView(c *ui.Context, st app.State) {
	if st.CurrentWorkspace == "" {
		emptyPanel(c, "选择工作空间后即可查看标签建议。")
		return
	}
	t := c.Theme()
	tags := st.Tags
	readOnly := st.TagsReadOnly()
	ui.Column(c).Grow(1).FillHeight().Gap(10).Children(func() {
		s.tagsToolbar(c, tags)
		if readOnly {
			ui.Box(c).Padding(6, 10).Radius(6).Background(t.Surface).Children(func() {
				ui.Text(c, "只读：离线状态，标签建议与标签库不可修改。").FontSize(11).TextColor(t.Warning).Wrap()
			})
		}
		if tags.Err != "" {
			ui.Text(c, tags.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if tags.Notice != "" {
			ui.Text(c, tags.Notice).FontSize(11).TextColor(noticeColor(tags.Notice, t)).Wrap()
		}
		ui.Row(c).Grow(1).FillWidth().Gap(12).Children(func() {
			s.suggestionInbox(c, tags, readOnly)
			s.vocabularyManager(c, st, tags, readOnly)
		})
	})
}

func (s *Shell) tagsToolbar(c *ui.Context, tags app.TagsState) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "标签").FontSize(14).Bold()
		ui.Text(c, sourceLabel(tags.Source)).FontSize(11).TextColor(t.TextMuted)
		ui.Text(c, fmt.Sprintf("%d 条建议 · %d 个标签", len(tags.Suggestions), len(tags.Vocabulary))).FontSize(11).TextColor(t.TextMuted)
		ui.Box(c).Grow(1)
		ui.Button(c, "刷新标签").OnClick(func() {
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
			ui.Text(c, "建议收件箱").FontSize(12).Bold()
			ui.Box(c).Grow(1)
			ui.Text(c, fmt.Sprintf("%d 待处理", len(tags.Suggestions))).FontSize(10).TextColor(t.TextMuted)
		})
		ui.Text(c, "分类器为任务提议的标签；应用会写入任务，忽略会记录驳回（已有标签与拟新增名称均可）。").
			FontSize(10).TextColor(t.TextMuted).Wrap()
		ui.Divider(c)
		if len(tags.Suggestions) == 0 {
			ui.Text(c, "暂无待处理建议。").FontSize(11).TextColor(t.TextMuted)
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
					ui.Text(c, "新标签").FontSize(8).TextColor(t.TextMuted)
				}
			})
			meta := "置信度 " + suggestion.Confidence
			if suggestion.Confidence == "" {
				meta = "置信度未知"
			}
			if suggestion.Reason != "" {
				meta += " · " + suggestion.Reason
			}
			ui.Text(c, meta).FontSize(10).TextColor(t.TextMuted).Wrap()
			if readOnly {
				ui.Text(c, "只读").FontSize(9).TextColor(t.TextMuted)
				return
			}
			ui.Row(c).Gap(6).Children(func() {
				apply := ui.PrimaryButton(c, "应用「"+name+"」").Disabled(readOnly)
				apply.OnClick(func() {
					if s.Actions == nil {
						return
					}
					s.Actions.AcceptTagSuggestion(suggestion.TaskID, suggestion.ClassifierRunID, suggestion.TagID, suggestion.ProposedName)
				})
				if suggestion.CanDismiss() {
					ui.Button(c, "忽略「"+name+"」").Disabled(readOnly).OnClick(func() {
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
			ui.Text(c, "标签库").FontSize(12).Bold()
			ui.Box(c).Grow(1)
			archivedLabel := "显示已归档"
			if tags.IncludeArchived {
				archivedLabel = "隐藏已归档"
			}
			ui.Button(c, archivedLabel).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ToggleTagsArchived()
				}
			})
			if !readOnly {
				ui.Button(c, "新建标签").OnClick(func() {
					s.resetTagForm("")
				})
			}
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "筛选").FontSize(10).TextColor(t.TextMuted)
			ui.TextInput(c, &s.tagFilter).Placeholder("按名称或描述过滤").Width(200)
		})
		if len(tags.Vocabulary) == 0 {
			ui.Text(c, "暂无标签。新建一个标签后即可归类任务。").FontSize(11).TextColor(t.TextMuted)
		} else {
			query := s.tagFilter
			if query == "" {
				query = tags.Filter
			}
			visible := filterTags(tags.Vocabulary, query)
			if len(visible) == 0 {
				ui.Text(c, "没有匹配的标签。").FontSize(11).TextColor(t.TextMuted)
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
					ui.Text(c, "已归档").FontSize(9).TextColor(t.Warning)
				}
				ui.Box(c).Grow(1)
				if !readOnly {
					ui.Button(c, "编辑「"+tag.Name+"」").OnClick(func() {
						s.resetTagForm(tag.ID)
						s.tagName = tag.Name
						s.tagDescription = tag.Description
						s.tagColor = tag.Color
						s.tagParentID = tag.ParentTagID
						if s.Actions != nil {
							s.Actions.SelectTag(tag.ID)
						}
					})
					archiveLabel := "归档「" + tag.Name + "」"
					if tag.Archived {
						archiveLabel = "恢复「" + tag.Name + "」"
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
				ui.Text(c, "父标签："+parent).FontSize(9).TextColor(t.TextMuted)
			}
		})
	})
}

func (s *Shell) tagForm(c *ui.Context, tags app.TagsState, readOnly bool) {
	t := c.Theme()
	title := "新建标签"
	if s.tagEditingID != "" {
		title = "编辑标签"
	}
	ui.Divider(c)
	ui.Column(c).Gap(6).Children(func() {
		ui.Row(c).Gap(6).Children(func() {
			ui.Text(c, title).FontSize(12).Bold()
			ui.Box(c).Grow(1)
			if s.tagEditingID != "" {
				ui.Button(c, "清空").OnClick(func() { s.resetTagForm("") })
			}
		})
		ui.Field(c, "名称", func() {
			ui.TextInput(c, &s.tagName).Placeholder("例如 bug").Width(280)
		})
		ui.Field(c, "描述", func() {
			ui.TextInput(c, &s.tagDescription).Placeholder("可选").Width(400)
		})
		ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Children(func() {
				ui.Text(c, "颜色").FontSize(10).TextColor(t.TextMuted)
				ui.TextInput(c, &s.tagColor).Placeholder("#64748b").Width(120)
			})
			if parsed, ok := parseTagColor(s.tagColor); ok {
				ui.Text(c, "预览").FontSize(10).Padding(2, 6).Radius(4).
					Background(parsed).TextColor(contrastOn(parsed))
			} else {
				ui.Text(c, "颜色需为 #RRGGBB").FontSize(9).TextColor(t.TextMuted)
			}
		})
		ui.Text(c, "父标签").FontSize(10).TextColor(t.TextMuted)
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
				ui.Text(c, "无").FontSize(10).TextColor(color)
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
			save := ui.PrimaryButton(c, "保存标签").Disabled(readOnly || strings.TrimSpace(s.tagName) == "")
			save.OnClick(func() {
				if s.Actions == nil {
					return
				}
				s.Actions.UpsertTag(s.tagEditingID, s.tagName, s.tagDescription, s.tagColor, s.tagParentID)
				s.resetTagForm("")
			})
			ui.Button(c, "取消").OnClick(func() { s.resetTagForm("") })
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
