package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// boardView renders the interactive kanban board. Session and approval panels
// live in panels.go and are untouched by the board lane.
func (s *Shell) boardView(c *ui.Context, st app.State) {
	board := s.currentBoard(st)
	if st.CurrentWorkspace == "" {
		emptyPanel(c, i18n.T("board.emptyWorkspace"))
		return
	}
	readOnly := st.BoardReadOnly()
	t := c.Theme()
	ui.Column(c).Grow(1).FillHeight().Gap(10).Children(func() {
		s.boardToolbar(c, st, board, readOnly)
		if readOnly {
			ui.Box(c).Padding(6, 10).Radius(6).Background(t.Surface).Children(func() {
				ui.Text(c, i18n.T("board.readOnlyBanner")).FontSize(11).TextColor(t.Warning).Wrap()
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
			emptyPanel(c, i18n.T("board.empty"))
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
			title = i18n.T("board.title")
		}
		ui.Text(c, title).FontSize(14).Bold()
		ui.Text(c, sourceLabel(board.Source)).FontSize(11).TextColor(t.TextMuted)
		if board.Source == app.SourceCache && !board.LoadedAt.IsZero() {
			ui.Text(c, i18n.T("common.cachedAt", i18n.FormatTimeOfDay(board.LoadedAt))).FontSize(11).TextColor(t.TextMuted)
		}
		ui.Text(c, i18n.T("board.cardCount", i18n.FormatNumber(int64(board.Kanban.TotalCards())))).FontSize(11).TextColor(t.TextMuted)
		ui.Box(c).Grow(1)
		if !readOnly {
			ui.Button(c, i18n.T("board.newTask")).OnClick(func() {
				s.createOpen = !s.createOpen
			})
		}
		ui.Button(c, i18n.T("common.refresh")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshBoard()
			}
		})
	})

	tags := boardTags(board)
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		ui.Text(c, i18n.T("board.tags")).FontSize(10).TextColor(t.TextMuted)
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
			ui.Text(c, i18n.T("board.unlabeled")).FontSize(10).TextColor(labelColor)
		})
		if board.Kanban.Filtered() {
			ui.Button(c, i18n.T("board.clearFilter")).OnClick(func() {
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
			ui.Text(c, i18n.T("board.column.empty")).FontSize(11).TextColor(t.TextMuted)
		} else if len(cards) == 0 {
			ui.Text(c, i18n.T("board.column.filteredEmpty")).FontSize(11).TextColor(t.TextMuted)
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
	confirmLabel := i18n.T("board.confirm.confirm")
	switch dialog.Kind {
	case app.DialogRunTask:
		title = i18n.T("board.confirm.runTitle")
		body = i18n.T("board.confirm.runBody", dialog.TaskTitle)
		if dialog.AgentID == "" {
			body += i18n.T("board.confirm.runNoAgent")
		}
		if dialog.PreferredDeviceID != "" {
			body += i18n.T("board.confirm.runDevice", dialog.PreferredDeviceID)
		}
		confirmLabel = i18n.T("board.confirm.run")
	case app.DialogArchiveTask:
		title = i18n.T("board.confirm.archiveTitle")
		body = i18n.T("board.confirm.archiveBody", dialog.TaskTitle)
		confirmLabel = i18n.T("board.confirm.archive")
	case app.DialogWIPOverride:
		title = i18n.T("board.confirm.wipTitle")
		body = i18n.T("board.confirm.wipBody", dialog.WIPCount, dialog.WIPLimit, dialog.TaskTitle)
		confirmLabel = i18n.T("board.confirm.wip")
	case app.DialogStartOverride:
		title = i18n.T("board.confirm.blockedTitle")
		body = i18n.T("board.confirm.blockedBody", dialog.TaskTitle)
		if dialog.OverrideNote != "" {
			body += i18n.T("board.confirm.reason", dialog.OverrideNote)
		}
		confirmLabel = i18n.T("board.confirm.override")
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
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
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
			ui.Text(c, i18n.T("board.create.title")).FontSize(12).Bold()
			ui.Field(c, i18n.T("board.create.titleField"), func() {
				ui.TextInput(c, &s.createTitle).Placeholder(i18n.T("board.create.titlePlaceholder")).Width(420)
			})
			ui.Field(c, i18n.T("board.create.description"), func() {
				ui.TextInput(c, &s.createDesc).Placeholder(i18n.T("board.create.descriptionPlaceholder")).Width(420)
			})
			ui.Row(c).Gap(12).Children(func() {
				ui.Column(c).Children(func() {
					ui.Text(c, i18n.T("board.create.column")).FontSize(10).TextColor(t.TextMuted)
					idx := s.createColumn
					ui.Segmented(c, &idx, names...).OnChange(func() { s.createColumn = idx })
				})
				ui.Column(c).Children(func() {
					ui.Text(c, i18n.T("board.create.priority")).FontSize(10).TextColor(t.TextMuted)
					prio := s.createPriority
					ui.Segmented(c, &prio, "P0", "P1", "P2", "P3").OnChange(func() { s.createPriority = prio })
				})
			})
			ui.Row(c).Gap(8).Children(func() {
				ui.PrimaryButton(c, i18n.T("board.create.submit")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					if strings.TrimSpace(s.createTitle) == "" {
						return
					}
					col := cols[s.createColumn]
					s.Actions.CreateTask(col.ID, s.createTitle, s.createDesc, fmt.Sprintf("P%d", s.createPriority))
					s.createOpen = false
					s.createTitle = ""
					s.createDesc = ""
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.createOpen = false })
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
