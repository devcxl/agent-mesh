package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

func (s *Shell) boardDetail(c *ui.Context, st app.State, board app.BoardState, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	ui.Column(c).Key("detail").Width(360).FillHeight().Padding(10).Gap(8).
		Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).FillWidth().Gap(6).Children(func() {
			ui.Text(c, card.Title).FontSize(13).Bold().Wrap().Grow(1)
			ui.Button(c, i18n.T("board.detail.close")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.CloseTaskDetail()
				}
			})
		})
		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				s.detailMeta(c, board, card)
				if card.Description != "" {
					ui.Text(c, i18n.T("board.detail.description")).FontSize(10).TextColor(t.TextMuted)
					ui.Text(c, card.Description).FontSize(11).Wrap()
				}
				if len(card.Tags) > 0 {
					ui.Text(c, i18n.T("board.detail.tags")).FontSize(10).TextColor(t.TextMuted)
					ui.Row(c).Gap(4).Children(func() {
						for _, tag := range card.Tags {
							tagChip(c, tag)
							if tag.Source != "" && !strings.Contains(tag.Source, "UNSPECIFIED") {
								ui.Text(c, strings.TrimPrefix(tag.Source, "TAG_SOURCE_")).FontSize(8).TextColor(t.TextMuted)
							}
						}
					})
				}
				s.detailRelations(c, board, card)
				s.detailGraph(c, st, board, card, readOnly)
				if card.ReviewNote != "" {
					ui.Box(c).FillWidth().Padding(8).Radius(6).Border(1, t.Warning).Children(func() {
						ui.Column(c).Gap(2).Children(func() {
							ui.Text(c, i18n.T("board.detail.reviewNote")).FontSize(10).TextColor(t.Warning).Bold()
							ui.Text(c, card.ReviewNote).FontSize(11).Wrap()
						})
					})
				}
				s.detailEvents(c, st, card)
			})
		})
		if readOnly {
			ui.Text(c, i18n.T("board.detail.readOnly")).FontSize(10).TextColor(t.TextMuted)
			return
		}
		s.detailActions(c, st, board, card)
	})
}

func (s *Shell) detailMeta(c *ui.Context, board app.BoardState, card *kanban.Card) {
	t := c.Theme()
	colName := card.ColumnID
	if col := board.Kanban.Column(card.ColumnID); col != nil {
		colName = col.Name
	}
	rows := [][2]string{{i18n.T("board.detail.column"), colName}}
	if p := priorityText(card.Priority); p != "" {
		rows = append(rows, [2]string{i18n.T("board.detail.priority"), p})
	}
	if card.AssigneeAgentID != "" {
		rows = append(rows, [2]string{"Agent", shortID(card.AssigneeAgentID)})
	}
	if card.WorktreeID != "" {
		rows = append(rows, [2]string{"Worktree", shortID(card.WorktreeID)})
	}
	if card.PreferredDeviceID != "" {
		rows = append(rows, [2]string{i18n.T("board.detail.preferredDevice"), shortID(card.PreferredDeviceID)})
	}
	if card.ActiveSessionID != "" {
		rows = append(rows, [2]string{i18n.T("board.detail.activeSession"), shortID(card.ActiveSessionID)})
	}
	if !card.UpdatedAt.IsZero() {
		rows = append(rows, [2]string{i18n.T("board.detail.updated"), i18n.FormatShortDateTime(card.UpdatedAt.Local())})
	}
	for _, row := range rows {
		ui.Row(c).Gap(8).Children(func() {
			ui.Text(c, row[0]).FontSize(10).TextColor(t.TextMuted).Width(64)
			ui.Text(c, row[1]).FontSize(11)
		})
	}
}

func (s *Shell) detailRelations(c *ui.Context, board app.BoardState, card *kanban.Card) {
	t := c.Theme()
	if card.ParentTaskID != "" {
		parent := board.Kanban.Card(card.ParentTaskID)
		label := shortID(card.ParentTaskID)
		if parent != nil {
			label = parent.Title
		}
		ui.Row(c).Gap(6).Children(func() {
			ui.Text(c, i18n.T("board.detail.parent")).FontSize(10).TextColor(t.TextMuted)
			ui.Text(c, label).FontSize(11).TextColor(t.Accent).OnClick(func() {
				if s.Actions != nil {
					s.Actions.SelectTask(card.ParentTaskID)
				}
			})
		})
	}
	children := board.Kanban.Children(card.ID)
	if len(children) == 0 {
		return
	}
	ui.Text(c, i18n.T("board.detail.subtasks", len(children))).FontSize(10).TextColor(t.TextMuted)
	for _, child := range children {
		id := child.ID
		ui.Text(c, "· "+child.Title).FontSize(11).TextColor(t.Accent).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectTask(id)
			}
		})
	}
}

func (s *Shell) detailEvents(c *ui.Context, st app.State, card *kanban.Card) {
	t := c.Theme()
	events := st.Board.Events
	if events.TaskID != card.ID {
		return
	}
	ui.Divider(c)
	ui.Row(c).Gap(6).Children(func() {
		ui.Text(c, i18n.T("board.detail.events")).FontSize(10).TextColor(t.TextMuted).Bold()
		ui.Box(c).Grow(1)
		ui.Button(c, i18n.T("common.refresh")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshTaskEvents(card.ID)
			}
		})
	})
	if events.Loading {
		ui.Row(c).Gap(6).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("board.detail.loadingEvents")).FontSize(10).TextColor(t.TextMuted)
		})
	}
	if events.Err != "" {
		ui.Text(c, events.Err).FontSize(10).TextColor(t.Danger).Wrap()
	}
	for _, ev := range events.Items {
		ui.Row(c).Gap(6).Children(func() {
			ui.Text(c, eventLabel(ev.EventType)).FontSize(10)
			ui.Box(c).Grow(1)
			if !ev.CreatedAt.IsZero() {
				ui.Text(c, i18n.FormatShortDateTime(ev.CreatedAt.Local())).FontSize(9).TextColor(t.TextMuted)
			}
		})
		if ev.FromColumnID != "" && ev.ToColumnID != "" {
			ui.Text(c, "  "+shortID(ev.FromColumnID)+" → "+shortID(ev.ToColumnID)).FontSize(9).TextColor(t.TextMuted)
		}
	}
	if events.NextPageToken != "" && !events.Loading {
		ui.Button(c, i18n.T("board.detail.loadMore")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.LoadMoreTaskEvents()
			}
		})
	}
}

func (s *Shell) detailActions(c *ui.Context, st app.State, board app.BoardState, card *kanban.Card) {
	t := c.Theme()
	blocked := st.TaskGraph.TaskID == card.ID && st.TaskGraph.Graph.TaskID != "" && st.TaskGraph.Graph.Blocked()
	ui.Divider(c)
	ui.Row(c).Gap(6).Wrap().Children(func() {
		runLabel := i18n.T("board.detail.run")
		if blocked {
			runLabel = i18n.T("board.detail.blocked")
		}
		run := ui.PrimaryButton(c, runLabel).Disabled(card.ActiveSessionID != "" || blocked)
		run.OnClick(func() {
			if s.Actions != nil {
				s.Actions.RequestRunTask(card.ID)
			}
		})
		if card.ActiveSessionID != "" {
			ui.Button(c, i18n.T("board.detail.openSession")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.OpenSession(card.ActiveSessionID)
				}
			})
		}
		ui.Button(c, i18n.T("board.detail.archive")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RequestArchiveTask(card.ID)
			}
		})
	})
	ui.Text(c, i18n.T("board.detail.moveTo")).FontSize(10).TextColor(t.TextMuted)
	ui.Row(c).Gap(4).Wrap().Children(func() {
		for _, col := range board.Kanban.Columns() {
			if col.ID == card.ColumnID {
				continue
			}
			label := i18n.T("board.detail.moveLabel", col.Name)
			if board.Kanban.AtWIPLimit(col.ID) {
				label = i18n.T("board.detail.moveFull", col.Name)
			}
			target := col.ID
			ui.Button(c, label).OnClick(func() {
				if s.Actions != nil {
					s.Actions.MoveTask(card.ID, target, "")
				}
			})
		}
	})
}

func eventLabel(raw string) string {
	switch strings.TrimPrefix(raw, "TASK_EVENT_TYPE_") {
	case "CREATED":
		return i18n.T("event.created")
	case "UPDATED":
		return i18n.T("event.updated")
	case "MOVED":
		return i18n.T("event.moved")
	case "ASSIGNED":
		return i18n.T("event.assigned")
	case "SESSION_STARTED":
		return i18n.T("event.sessionStarted")
	case "SESSION_WAITING_APPROVAL":
		return i18n.T("event.sessionWaitingApproval")
	case "SESSION_COMPLETED":
		return i18n.T("event.sessionCompleted")
	case "SESSION_FAILED":
		return i18n.T("event.sessionFailed")
	case "SESSION_ABORTED":
		return i18n.T("event.sessionAborted")
	case "SESSION_CANCELLED":
		return i18n.T("event.sessionCancelled")
	case "SESSION_REAPED":
		return i18n.T("event.sessionReaped")
	case "WIP_OVERRIDE":
		return i18n.T("event.wipOverride")
	case "REVIEW_REJECTED":
		return i18n.T("event.reviewRejected")
	case "ARCHIVED":
		return i18n.T("event.archived")
	case "UNARCHIVED":
		return i18n.T("event.unarchived")
	case "TAG_ADDED":
		return i18n.T("event.tagAdded")
	case "TAG_REMOVED":
		return i18n.T("event.tagRemoved")
	case "TAG_DISMISSED":
		return i18n.T("event.tagDismissed")
	case "CLASSIFICATION_APPLIED":
		return i18n.T("event.classificationApplied")
	case "CLASSIFICATION_FAILED":
		return i18n.T("event.classificationFailed")
	default:
		return strings.TrimPrefix(raw, "TASK_EVENT_TYPE_")
	}
}
