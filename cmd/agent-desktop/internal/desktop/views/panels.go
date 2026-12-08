package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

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

func approvalStatusLabel(s string) string {
	s = strings.TrimPrefix(s, "APPROVAL_STATUS_")
	if s == "" || s == "UNSPECIFIED" {
		return "未知"
	}
	return s
}
