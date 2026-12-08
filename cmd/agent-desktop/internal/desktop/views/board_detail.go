package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

func (s *Shell) boardDetail(c *ui.Context, st app.State, board app.BoardState, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	ui.Column(c).Key("detail").Width(360).FillHeight().Padding(10).Gap(8).
		Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).FillWidth().Gap(6).Children(func() {
			ui.Text(c, card.Title).FontSize(13).Bold().Wrap().Grow(1)
			ui.Button(c, "关闭").OnClick(func() {
				if s.Actions != nil {
					s.Actions.CloseTaskDetail()
				}
			})
		})
		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				s.detailMeta(c, board, card)
				if card.Description != "" {
					ui.Text(c, "描述").FontSize(10).TextColor(t.TextMuted)
					ui.Text(c, card.Description).FontSize(11).Wrap()
				}
				if len(card.Tags) > 0 {
					ui.Text(c, "标签").FontSize(10).TextColor(t.TextMuted)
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
							ui.Text(c, "审阅备注").FontSize(10).TextColor(t.Warning).Bold()
							ui.Text(c, card.ReviewNote).FontSize(11).Wrap()
						})
					})
				}
				s.detailEvents(c, st, card)
			})
		})
		if readOnly {
			ui.Text(c, "只读模式：写操作已禁用。").FontSize(10).TextColor(t.TextMuted)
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
	rows := [][2]string{{"列", colName}}
	if p := priorityText(card.Priority); p != "" {
		rows = append(rows, [2]string{"优先级", p})
	}
	if card.AssigneeAgentID != "" {
		rows = append(rows, [2]string{"Agent", shortID(card.AssigneeAgentID)})
	}
	if card.WorktreeID != "" {
		rows = append(rows, [2]string{"Worktree", shortID(card.WorktreeID)})
	}
	if card.PreferredDeviceID != "" {
		rows = append(rows, [2]string{"首选设备", shortID(card.PreferredDeviceID)})
	}
	if card.ActiveSessionID != "" {
		rows = append(rows, [2]string{"活动会话", shortID(card.ActiveSessionID)})
	}
	if !card.UpdatedAt.IsZero() {
		rows = append(rows, [2]string{"更新", card.UpdatedAt.Local().Format("01-02 15:04")})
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
			ui.Text(c, "父任务").FontSize(10).TextColor(t.TextMuted)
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
	ui.Text(c, fmt.Sprintf("子任务（%d）", len(children))).FontSize(10).TextColor(t.TextMuted)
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
		ui.Text(c, "事件").FontSize(10).TextColor(t.TextMuted).Bold()
		ui.Box(c).Grow(1)
		ui.Button(c, "刷新").OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshTaskEvents(card.ID)
			}
		})
	})
	if events.Loading {
		ui.Row(c).Gap(6).Children(func() {
			ui.Spinner(c)
			ui.Text(c, "加载事件…").FontSize(10).TextColor(t.TextMuted)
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
				ui.Text(c, ev.CreatedAt.Local().Format("01-02 15:04")).FontSize(9).TextColor(t.TextMuted)
			}
		})
		if ev.FromColumnID != "" && ev.ToColumnID != "" {
			ui.Text(c, "  "+shortID(ev.FromColumnID)+" → "+shortID(ev.ToColumnID)).FontSize(9).TextColor(t.TextMuted)
		}
	}
	if events.NextPageToken != "" && !events.Loading {
		ui.Button(c, "加载更多").OnClick(func() {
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
		runLabel := "使用 Agent 运行"
		if blocked {
			runLabel = "依赖未完成"
		}
		run := ui.PrimaryButton(c, runLabel).Disabled(card.ActiveSessionID != "" || blocked)
		run.OnClick(func() {
			if s.Actions != nil {
				s.Actions.RequestRunTask(card.ID)
			}
		})
		if card.ActiveSessionID != "" {
			ui.Button(c, "打开会话").OnClick(func() {
				if s.Actions != nil {
					s.Actions.OpenSession(card.ActiveSessionID)
				}
			})
		}
		ui.Button(c, "归档").OnClick(func() {
			if s.Actions != nil {
				s.Actions.RequestArchiveTask(card.ID)
			}
		})
	})
	ui.Text(c, "移动到").FontSize(10).TextColor(t.TextMuted)
	ui.Row(c).Gap(4).Wrap().Children(func() {
		for _, col := range board.Kanban.Columns() {
			if col.ID == card.ColumnID {
				continue
			}
			label := "→ " + col.Name
			if board.Kanban.AtWIPLimit(col.ID) {
				label += " (满)"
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
		return "创建"
	case "UPDATED":
		return "更新"
	case "MOVED":
		return "移动"
	case "ASSIGNED":
		return "指派"
	case "SESSION_STARTED":
		return "会话开始"
	case "SESSION_WAITING_APPROVAL":
		return "等待审批"
	case "SESSION_COMPLETED":
		return "会话完成"
	case "SESSION_FAILED":
		return "会话失败"
	case "SESSION_ABORTED":
		return "会话中止"
	case "SESSION_CANCELLED":
		return "会话取消"
	case "SESSION_REAPED":
		return "会话回收"
	case "WIP_OVERRIDE":
		return "WIP 超限"
	case "REVIEW_REJECTED":
		return "审核拒绝"
	case "ARCHIVED":
		return "归档"
	case "UNARCHIVED":
		return "取消归档"
	case "TAG_ADDED":
		return "添加标签"
	case "TAG_REMOVED":
		return "移除标签"
	case "TAG_DISMISSED":
		return "标签建议忽略"
	case "CLASSIFICATION_APPLIED":
		return "分类完成"
	case "CLASSIFICATION_FAILED":
		return "分类失败"
	default:
		return strings.TrimPrefix(raw, "TASK_EVENT_TYPE_")
	}
}
