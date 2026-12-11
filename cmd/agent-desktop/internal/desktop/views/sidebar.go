package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

func (s *Shell) sidebar(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Width(248).FillHeight().PaddingY(12).Background(t.Surface).Children(func() {
		ui.Text(c, "Agent Mesh").FontSize(15).Bold().PaddingX(16)
		ui.Text(c, "桌面工作台 · 会话 / 审批 / 看板").FontSize(11).TextColor(t.TextMuted).PaddingX(16).MarginBottom(10)
		if st.UserName != "" {
			ui.Text(c, st.UserName).FontSize(12).PaddingX(16).MarginBottom(8)
		}
		selected := "ws:" + st.CurrentWorkspace
		ui.Sidebar(c, &selected, func() {
			for _, ws := range st.Workspaces {
				ui.SidebarItem(c, "ws:"+ws.ID, nil, ws.Name)
			}
		}).Label("工作空间")
		if selected != "ws:"+st.CurrentWorkspace && strings.HasPrefix(selected, "ws:") && s.Actions != nil {
			s.Actions.SelectWorkspace(strings.TrimPrefix(selected, "ws:"))
		}
		ui.Box(c).Grow(1)
		s.nodeStatus(c, st.Node)
		ui.Text(c, "Agent Mesh 桌面工作台").FontSize(10).TextColor(t.TextMuted).PaddingX(16)
	})
}

func (s *Shell) nodeStatus(c *ui.Context, node app.NodeState) {
	t := c.Theme()
	ui.Column(c).PaddingX(16).PaddingY(10).Gap(4).Children(func() {
		ui.Row(c).Gap(6).Children(func() {
			label := "本地节点：离线"
			color := t.Danger
			if node.Reachable {
				label = "本地节点：在线"
				color = t.Success
			}
			ui.Text(c, label).FontSize(12).Bold().TextColor(color)
			if node.Supervised {
				ui.Text(c, "桌面端托管").FontSize(10).TextColor(t.TextMuted)
			}
		})
		if node.State != "" {
			ui.Text(c, "状态 "+node.State).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Protocol != "" {
			ui.Text(c, "协议 "+node.Protocol).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Version != "" {
			ui.Text(c, "版本 "+node.Version).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Reachable {
			wg := node.WGHandshake
			if wg == "" {
				wg = "未建立"
			}
			ui.Text(c, "WG 握手 "+wg).FontSize(11).TextColor(t.TextMuted)
		}
		if lease := node.LeaseSessionID; lease != "" {
			ui.Text(c, "租约会话 "+lease).FontSize(11).TextColor(t.TextMuted)
		}
		if node.FencingToken > 0 {
			ui.Text(c, fmt.Sprintf("Fencing %d", node.FencingToken)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Reachable && node.UptimeSeconds > 0 {
			ui.Text(c, "运行 "+formatUptime(node.UptimeSeconds)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.AutostartEnabled || node.SupervisorPhase != "" {
			ui.Text(c, "自动启动："+supervisorLabel(node)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.LastError != "" {
			ui.Text(c, node.LastError).FontSize(10).TextColor(t.Danger).Wrap()
		}
		// A gave-up/exited supervisor stops restarting on its own; offer an
		// explicit retry that re-runs the existing start path.
		if node.SupervisorPhase == "gave-up" || node.SupervisorPhase == "exited" {
			ui.Button(c, "重启本地节点").OnClick(func() {
				if s.Actions != nil {
					s.Actions.RestartNode()
				}
			})
		}
	})
}

func supervisorLabel(node app.NodeState) string {
	switch node.SupervisorPhase {
	case "starting":
		return "启动中"
	case "running":
		return "运行中"
	case "backoff":
		if node.Attempts > 0 {
			return fmt.Sprintf("异常退出，退避重试（第 %d 次）", node.Attempts)
		}
		return "异常退出，退避重试"
	case "gave-up":
		return "重试已达上限，已停止自动重启"
	case "exited":
		return "已退出（不再自动重启）"
	case "auth-failed":
		return "本地令牌失败，不重启"
	default:
		if node.AutostartEnabled {
			return "已启用，等待节点"
		}
		return "已禁用"
	}
}

func (s *Shell) offlineBanner(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Box(c).Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Warning).Children(func() {
		ui.Column(c).Gap(3).Children(func() {
			ui.Text(c, "离线只读模式").FontSize(12).Bold().TextColor(t.Warning)
			ui.Text(c, "Hub 不可达，显示最近一次缓存快照；离线时仅可浏览，写操作会在恢复连接后恢复。").FontSize(11).TextColor(t.TextMuted).Wrap()
			if st.LastError != "" {
				ui.Text(c, st.LastError).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
		})
	})
}

func formatUptime(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	d := seconds / 86400
	h := (seconds % 86400) / 3600
	m := (seconds % 3600) / 60
	sec := seconds % 60
	switch {
	case d > 0:
		return fmt.Sprintf("%dd %dh %dm", d, h, m)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, sec)
	default:
		return fmt.Sprintf("%ds", sec)
	}
}
