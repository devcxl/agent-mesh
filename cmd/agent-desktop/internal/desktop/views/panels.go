package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func (s *Shell) boardView(c *ui.Context, st app.State) {
	t := c.Theme()
	board := s.currentBoard(st)
	if st.CurrentWorkspace == "" {
		emptyPanel(c, "选择或创建一个工作空间后即可查看看板。")
		return
	}
	title := board.Snapshot.BoardName
	if title == "" {
		title = "看板"
	}
	ui.Row(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, title).FontSize(14).Bold()
		ui.Text(c, sourceLabel(board.Source)).FontSize(11).TextColor(t.TextMuted)
		if board.Source == app.SourceCache && !board.LoadedAt.IsZero() {
			ui.Text(c, "· 缓存于 "+board.LoadedAt.Format("15:04:05")).FontSize(11).TextColor(t.TextMuted)
		}
		ui.Box(c).Grow(1)
		ui.Text(c, fmt.Sprintf("%d 张卡片", len(board.Snapshot.Tasks))).FontSize(11).TextColor(t.TextMuted)
	})
	if board.Err != "" {
		ui.Text(c, board.Err).FontSize(10).TextColor(t.Danger).Wrap()
	}
	if len(board.Snapshot.Columns) == 0 {
		emptyPanel(c, "暂无缓存看板数据。连接 Hub 后会自动同步，本阶段不提供写操作。")
		return
	}
	byColumn := map[string][]hubclient.BoardTask{}
	for _, task := range board.Snapshot.Tasks {
		byColumn[task.ColumnID] = append(byColumn[task.ColumnID], task)
	}
	ui.ScrollHorizontal(c).Grow(1).FillHeight().Children(func() {
		ui.Row(c).FillHeight().Gap(12).Children(func() {
			for _, col := range board.Snapshot.Columns {
				tasks := byColumn[col.ID]
				ui.Column(c).Width(238).FillHeight().Padding(8).Gap(6).Radius(8).
					Background(t.Surface).Border(1, t.Border).Children(func() {
					ui.Row(c).FillWidth().Gap(6).Children(func() {
						ui.Text(c, col.Name).FontSize(12).Bold()
						ui.Box(c).Grow(1)
						ui.Badge(c, fmt.Sprintf("%d", len(tasks))).FontSize(10)
					})
					if len(tasks) == 0 {
						ui.Text(c, "暂无卡片").FontSize(11).TextColor(t.TextMuted)
						return
					}
					list := s.listFor(col.ID)
					ui.List(c, list, len(tasks), func(i int) {
						task := tasks[i]
						ui.Box(c).Key(task.ID).Width(214).Padding(8).Radius(6).
							Background(t.Background).Border(1, t.Border).Children(func() {
							ui.Text(c, task.Title).FontSize(12).Wrap()
							ui.Row(c).Gap(6).MarginTop(4).Children(func() {
								if p := priorityLabel(task.Priority); p != "" {
									ui.Text(c, p).FontSize(10).TextColor(t.TextMuted)
								}
								if task.ActiveSessionID != "" {
									ui.Text(c, "● 会话").FontSize(10).TextColor(t.Success)
								}
							})
						})
					}).Grow(1)
				})
			}
		})
	})
}

func (s *Shell) sessionView(c *ui.Context, st app.State) {
	t := c.Theme()
	session := s.currentSession(st)
	if session.SessionID == "" {
		emptyPanel(c, "从看板卡片或深链接 agentmesh://workspace/<id>/session/<id> 打开会话。")
		return
	}
	ui.Row(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, "会话 "+session.SessionID).FontSize(14).Bold()
		ui.Badge(c, sourceLabel(session.Source)).FontSize(10)
		ui.Box(c).Grow(1)
		if session.Status != "" {
			ui.Text(c, session.Status).FontSize(11).TextColor(t.TextMuted)
		}
	})
	ui.Box(c).Padding(12).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, "流式消息、思考链、工具块与 Diff 审阅在 phase 2 接入。").FontSize(12).TextColor(t.TextMuted).Wrap()
			cursor := session.LastEventID
			if cursor == "" {
				cursor = "（无缓存游标）"
			}
			ui.Text(c, "Last-Event-ID "+cursor).FontSize(11).TextColor(t.TextMuted)
			if session.Err != "" {
				ui.Text(c, session.Err).FontSize(11).TextColor(t.Danger).Wrap()
			}
		})
	})
}

func (s *Shell) approvalsView(c *ui.Context, st app.State) {
	t := c.Theme()
	approvals := s.currentApprovals(st)
	ui.Row(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, "审批收件箱").FontSize(14).Bold()
		ui.Badge(c, fmt.Sprintf("%d 待处理", len(approvals.Items))).FontSize(10)
		ui.Box(c).Grow(1)
		ui.Text(c, sourceLabel(approvals.Source)).FontSize(11).TextColor(t.TextMuted)
		if approvals.Source == app.SourceCache && !approvals.LoadedAt.IsZero() {
			ui.Text(c, "· 缓存于 "+approvals.LoadedAt.Format("15:04:05")).FontSize(11).TextColor(t.TextMuted)
		}
	})
	if approvals.Err != "" {
		ui.Text(c, approvals.Err).FontSize(10).TextColor(t.Danger).Wrap()
	}
	if len(approvals.Items) == 0 {
		emptyPanel(c, "没有待审批的操作。桌面审批动作（批准 / 修改后批准 / 拒绝）在 phase 2 接入。")
		return
	}
	ui.Column(c).Grow(1).Gap(6).Children(func() {
		for _, item := range approvals.Items {
			ui.Box(c).Key(item.ID).FillWidth().Padding(10).Radius(6).
				Background(t.Surface).Border(1, t.Border).Children(func() {
				ui.Row(c).Gap(8).Children(func() {
					ui.Text(c, item.ToolName).FontSize(12).Bold()
					ui.Badge(c, approvalStatusLabel(item.Status)).FontSize(10)
					ui.Box(c).Grow(1)
					if !item.CreatedAt.IsZero() {
						ui.Text(c, item.CreatedAt.Local().Format("01-02 15:04")).FontSize(10).TextColor(t.TextMuted)
					}
				})
				if item.RiskReason != "" {
					ui.Text(c, item.RiskReason).FontSize(11).TextColor(t.Warning).Wrap()
				}
				ui.Text(c, "会话 "+item.SessionID).FontSize(10).TextColor(t.TextMuted)
			})
		}
	})
}

func emptyPanel(c *ui.Context, msg string) {
	t := c.Theme()
	ui.Box(c).Padding(16).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Text(c, msg).FontSize(12).TextColor(t.TextMuted).Wrap()
	})
}

func sourceLabel(source app.Source) string {
	switch source {
	case app.SourceLive:
		return "实时"
	case app.SourceCache:
		return "缓存"
	default:
		return "无数据"
	}
}

func priorityLabel(p string) string {
	p = strings.TrimPrefix(p, "TASK_PRIORITY_")
	if p == "UNSPECIFIED" || p == "" {
		return ""
	}
	return p
}

func approvalStatusLabel(s string) string {
	s = strings.TrimPrefix(s, "APPROVAL_STATUS_")
	if s == "" || s == "UNSPECIFIED" {
		return "未知"
	}
	return s
}
