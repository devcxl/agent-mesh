package views

import (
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
		ui.Text(c, "agent-desktop · phase 2").FontSize(10).TextColor(t.TextMuted).PaddingX(16)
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
		})
		if node.State != "" {
			ui.Text(c, "状态 "+node.State).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Protocol != "" {
			ui.Text(c, "协议 "+node.Protocol).FontSize(11).TextColor(t.TextMuted)
		}
		version := node.Version
		if version == "" {
			version = "未上报"
		}
		ui.Text(c, "版本 "+version).FontSize(11).TextColor(t.TextMuted)
		wg := node.WGHandshake
		if wg == "" {
			wg = "未上报"
		}
		ui.Text(c, "WG 握手 "+wg).FontSize(11).TextColor(t.TextMuted)
		if node.LastError != "" {
			ui.Text(c, node.LastError).FontSize(10).TextColor(t.Danger).Wrap()
		}
	})
}

func (s *Shell) offlineBanner(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Box(c).Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Warning).Children(func() {
		ui.Column(c).Gap(3).Children(func() {
			ui.Text(c, "离线只读模式").FontSize(12).Bold().TextColor(t.Warning)
			ui.Text(c, "Hub 不可达，显示最近一次缓存快照；本阶段不提供任何写操作。").FontSize(11).TextColor(t.TextMuted).Wrap()
			if st.LastError != "" {
				ui.Text(c, st.LastError).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
		})
	})
}
