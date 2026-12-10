package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// boardView renders the interactive kanban board. Session and approval panels
// live in panels.go and are untouched by the board lane.
func (s *Shell) boardView(c *ui.Context, st app.State) {
	board := s.currentBoard(st)
	if st.CurrentWorkspace == "" {
		emptyPanel(c, "选择或创建一个工作空间后即可查看看板。")
		return
	}
	readOnly := st.BoardReadOnly()
	t := c.Theme()
	ui.Column(c).Grow(1).FillHeight().Gap(10).Children(func() {
		s.boardToolbar(c, st, board, readOnly)
		if readOnly {
			ui.Box(c).Padding(6, 10).Radius(6).Background(t.Surface).Children(func() {
				ui.Text(c, "只读：离线缓存或无实时连接，拖拽与写操作已禁用。").FontSize(11).TextColor(t.Warning).Wrap()
			})
		}
		if board.Err != "" {
			ui.Text(c, board.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if board.Dialog != nil {
			s.boardConfirm(c, board, readOnly)
		}
		if s.createOpen && !readOnly {
			s.createTaskPanel(c, board)
		}
		if len(board.Kanban.Order) == 0 {
			emptyPanel(c, "暂无看板列。连接 Hub 后会自动同步。")
			return
		}
		ui.Row(c).Grow(1).FillWidth().Gap(12).Children(func() {
			s.boardColumns(c, board, readOnly)
			if card := board.Kanban.SelectedCard(); card != nil {
				s.boardDetail(c, st, board, card, readOnly)
			}
		})
	})
}

func (s *Shell) boardToolbar(c *ui.Context, st app.State, board app.BoardState, readOnly bool) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		title := board.Snapshot.BoardName
		if title == "" {
			title = "看板"
		}
		ui.Text(c, title).FontSize(14).Bold()
		ui.Text(c, sourceLabel(board.Source)).FontSize(11).TextColor(t.TextMuted)
		if board.Source == app.SourceCache && !board.LoadedAt.IsZero() {
			ui.Text(c, "· 缓存于 "+board.LoadedAt.Format("15:04:05")).FontSize(11).TextColor(t.TextMuted)
		}
		ui.Text(c, fmt.Sprintf("%d 张卡片", board.Kanban.TotalCards())).FontSize(11).TextColor(t.TextMuted)
		ui.Box(c).Grow(1)
		if !readOnly {
			ui.Button(c, "新建任务").OnClick(func() {
				s.createOpen = !s.createOpen
			})
		}
		ui.Button(c, "刷新").OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshBoard()
			}
		})
	})

	tags := boardTags(board)
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		ui.Text(c, "标签").FontSize(10).TextColor(t.TextMuted)
		for _, tag := range tags {
			selected := board.Kanban.Filter.HasTag(tag.ID)
			chip := ui.Box(c).Key("tag-"+tag.ID).Padding(2, 7).Radius(9).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ToggleTagFilter(tag.ID)
				}
			})
			if selected {
				chip.Background(t.Accent)
			} else {
				chip.Background(t.Surface).Border(1, t.Border)
			}
			chip.Children(func() {
				ui.Text(c, tag.Name).FontSize(10).TextColor(chipTextColor(tag.Color, selected, t))
			})
		}
		unlabeled := ui.Box(c).Key("tag-unlabeled").Padding(2, 7).Radius(9).OnClick(func() {
			if s.Actions != nil {
				s.Actions.ToggleUnlabeledFilter()
			}
		})
		if board.Kanban.Filter.Unlabeled {
			unlabeled.Background(t.Accent)
		} else {
			unlabeled.Background(t.Surface).Border(1, t.Border)
		}
		unlabeled.Children(func() {
			labelColor := t.TextMuted
			if board.Kanban.Filter.Unlabeled {
				labelColor = t.AccentText
			}
			ui.Text(c, "未打标").FontSize(10).TextColor(labelColor)
		})
		if board.Kanban.Filtered() {
			ui.Button(c, "清除筛选").OnClick(func() {
				if s.Actions == nil {
					return
				}
				for _, tag := range tags {
					if board.Kanban.Filter.HasTag(tag.ID) {
						s.Actions.ToggleTagFilter(tag.ID)
					}
				}
				if board.Kanban.Filter.Unlabeled {
					s.Actions.ToggleUnlabeledFilter()
				}
			})
		}
	})
}

func (s *Shell) boardColumns(c *ui.Context, board app.BoardState, readOnly bool) {
	ui.ScrollHorizontal(c).Grow(1).FillHeight().Children(func() {
		ui.Row(c).FillHeight().Gap(12).Children(func() {
			for _, col := range board.Kanban.Columns() {
				s.boardColumn(c, board, col, readOnly)
			}
		})
	})
}

func (s *Shell) boardColumn(c *ui.Context, board app.BoardState, col *kanban.Column, readOnly bool) {
	t := c.Theme()
	count := board.Kanban.Count(col.ID)
	atLimit := board.Kanban.AtWIPLimit(col.ID)
	collapsed := board.Kanban.IsCollapsed(col.ID)

	ui.Column(c).Key("col-"+col.ID).Width(252).FillHeight().Padding(8).Gap(6).Radius(8).
		Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			toggle := "▾"
			if collapsed {
				toggle = "▸"
			}
			ui.Text(c, toggle).FontSize(11).TextColor(t.TextMuted).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ToggleColumnCollapsed(col.ID)
				}
			})
			ui.Text(c, col.Name).FontSize(12).Bold()
			ui.Box(c).Grow(1)
			wip := fmt.Sprintf("%d", count)
			if col.WIPLimit > 0 {
				wip = fmt.Sprintf("%d/%d", count, col.WIPLimit)
			}
			color := t.TextMuted
			if atLimit {
				color = t.Danger
			}
			dot := ""
			if atLimit {
				dot = "● "
			}
			ui.Text(c, dot+wip).FontSize(10).TextColor(color).Bold()
		})
		ui.Divider(c)
		if collapsed {
			return
		}
		cards := board.Kanban.VisibleCards(col.ID)
		total := board.Kanban.Count(col.ID)
		if total == 0 {
			ui.Text(c, "暂无卡片").FontSize(11).TextColor(t.TextMuted)
		} else if len(cards) == 0 {
			ui.Text(c, "（筛选后为空）").FontSize(11).TextColor(t.TextMuted)
		}
		list := s.listFor(col.ID)
		cardsRef := cards
		list.Key = func(i int) any {
			if i >= 0 && i < len(cardsRef) {
				return cardsRef[i].ID
			}
			return i
		}
		el := ui.List(c, list, len(cards), func(i int) {
			s.boardCard(c, board, col, cards[i], readOnly)
		}).Grow(1).Padding(2).Radius(8)
		if !readOnly {
			if dropped, ok := ui.Drop[*kanban.Card](el); ok && dropped != nil {
				if s.Actions != nil {
					s.Actions.MoveTask(dropped.ID, col.ID, "")
				}
			}
			if _, over := ui.DragOver[*kanban.Card](el); over {
				el.Border(2, t.Accent)
			}
		}
	})
}

// boardConfirm renders the in-flow confirmation panel (run / archive / WIP
// override). It is data-driven from app.BoardDialog so headless tests can assert
// it without a modal.
func (s *Shell) boardConfirm(c *ui.Context, board app.BoardState, readOnly bool) {
	dialog := board.Dialog
	if dialog == nil {
		return
	}
	t := c.Theme()
	title := ""
	body := ""
	confirmLabel := "确认"
	switch dialog.Kind {
	case app.DialogRunTask:
		title = "使用 Agent 启动会话？"
		body = fmt.Sprintf("任务「%s」将启动一个 Agent 会话。", dialog.TaskTitle)
		if dialog.AgentID == "" {
			body += " 未指派 Agent，Hub 将使用工作空间默认 Agent。"
		}
		if dialog.PreferredDeviceID != "" {
			body += " 首选设备：" + dialog.PreferredDeviceID + "。"
		}
		confirmLabel = "启动"
	case app.DialogArchiveTask:
		title = "归档任务？"
		body = fmt.Sprintf("任务「%s」将从看板移除（可在 Hub 取消归档）。", dialog.TaskTitle)
		confirmLabel = "归档"
	case app.DialogWIPOverride:
		title = "超出 WIP 上限"
		body = fmt.Sprintf("目标列已达上限（%d/%d）。仍要把「%s」移入吗？", dialog.WIPCount, dialog.WIPLimit, dialog.TaskTitle)
		confirmLabel = "强制移动"
	case app.DialogStartOverride:
		title = "存在未完成依赖"
		body = fmt.Sprintf("任务「%s」仍有未完成的依赖。确认忽略依赖并启动会话吗？", dialog.TaskTitle)
		if dialog.OverrideNote != "" {
			body += " 理由：" + dialog.OverrideNote + "。"
		}
		confirmLabel = "忽略依赖并启动"
	}
	ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Warning).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, title).FontSize(12).Bold().TextColor(t.Warning)
			ui.Text(c, body).FontSize(11).Wrap()
			ui.Row(c).Gap(8).Children(func() {
				ui.PrimaryButton(c, confirmLabel).Disabled(readOnly).OnClick(func() {
					if s.Actions != nil {
						s.Actions.ConfirmBoardDialog()
					}
				})
				ui.Button(c, "取消").OnClick(func() {
					if s.Actions != nil {
						s.Actions.CancelBoardDialog()
					}
				})
			})
		})
	})
}

func (s *Shell) createTaskPanel(c *ui.Context, board app.BoardState) {
	t := c.Theme()
	cols := board.Kanban.Columns()
	if len(cols) == 0 {
		return
	}
	if s.createColumn < 0 || s.createColumn >= len(cols) {
		s.createColumn = 0
	}
	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}
	ui.Box(c).FillWidth().Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, "新建任务").FontSize(12).Bold()
			ui.Field(c, "标题", func() {
				ui.TextInput(c, &s.createTitle).Placeholder("一句话描述任务").Width(420)
			})
			ui.Field(c, "描述", func() {
				ui.TextInput(c, &s.createDesc).Placeholder("可选").Width(420)
			})
			ui.Row(c).Gap(12).Children(func() {
				ui.Column(c).Children(func() {
					ui.Text(c, "列").FontSize(10).TextColor(t.TextMuted)
					idx := s.createColumn
					ui.Segmented(c, &idx, names...).OnChange(func() { s.createColumn = idx })
				})
				ui.Column(c).Children(func() {
					ui.Text(c, "优先级").FontSize(10).TextColor(t.TextMuted)
					prio := s.createPriority
					ui.Segmented(c, &prio, "P0", "P1", "P2", "P3").OnChange(func() { s.createPriority = prio })
				})
			})
			ui.Row(c).Gap(8).Children(func() {
				ui.PrimaryButton(c, "创建").OnClick(func() {
					if s.Actions == nil {
						return
					}
					col := cols[s.createColumn]
					s.Actions.CreateTask(col.ID, s.createTitle, s.createDesc, fmt.Sprintf("P%d", s.createPriority))
					s.createOpen = false
					s.createTitle = ""
					s.createDesc = ""
				})
				ui.Button(c, "取消").OnClick(func() { s.createOpen = false })
			})
		})
	})
}

func boardTags(board app.BoardState) []tagView {
	seen := map[string]bool{}
	var out []tagView
	for _, col := range board.Kanban.Columns() {
		for _, card := range board.Kanban.CardsIn(col.ID) {
			for _, tag := range card.Tags {
				if tag.ID == "" || seen[tag.ID] {
					continue
				}
				seen[tag.ID] = true
				out = append(out, tagView{ID: tag.ID, Name: tag.Name, Color: tag.Color})
			}
		}
	}
	for _, tag := range board.Snapshot.Tags {
		if tag.ID == "" || seen[tag.ID] {
			continue
		}
		seen[tag.ID] = true
		out = append(out, tagView{ID: tag.ID, Name: tag.Name, Color: tag.Color})
	}
	return out
}

type tagView struct {
	ID    string
	Name  string
	Color string
}

func chipTextColor(hex string, selected bool, t *ui.Theme) ui.Color {
	if selected {
		return t.AccentText
	}
	// Unselected chips sit on the light surface, so the tag's inverted color
	// (chosen to contrast with the tag fill, not the surface) would be white
	// on white. Keep the label readable instead.
	return t.TextMuted
}

func priorityText(p string) string {
	p = strings.TrimPrefix(p, "TASK_PRIORITY_")
	if p == "UNSPECIFIED" || p == "" {
		return ""
	}
	return p
}
