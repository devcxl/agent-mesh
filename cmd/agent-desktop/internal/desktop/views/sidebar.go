package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func (s *Shell) sidebar(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Width(248).FillHeight().PaddingY(12).Background(t.Surface).Children(func() {
		ui.Text(c, i18n.T("app.name")).FontSize(15).Bold().PaddingX(16)
		ui.Text(c, i18n.T("sidebar.tagline")).FontSize(11).TextColor(t.TextMuted).PaddingX(16).MarginBottom(10)
		if st.UserName != "" {
			ui.Text(c, st.UserName).FontSize(12).PaddingX(16).MarginBottom(8)
		}
		selected := "ws:" + st.CurrentWorkspace
		ui.Sidebar(c, &selected, func() {
			for _, ws := range st.Workspaces {
				ui.SidebarItem(c, "ws:"+ws.ID, nil, ws.Name)
			}
		}).Label(i18n.T("sidebar.workspaces"))
		if selected != "ws:"+st.CurrentWorkspace && strings.HasPrefix(selected, "ws:") && s.Actions != nil {
			s.Actions.SelectWorkspace(strings.TrimPrefix(selected, "ws:"))
		}
		ui.Box(c).Grow(1)
		s.nodeStatus(c, st.Node)
		ui.Text(c, i18n.T("sidebar.footer")).FontSize(10).TextColor(t.TextMuted).PaddingX(16)
	})
}

func (s *Shell) nodeStatus(c *ui.Context, node app.NodeState) {
	t := c.Theme()
	ui.Column(c).PaddingX(16).PaddingY(10).Gap(4).Children(func() {
		ui.Row(c).Gap(6).Children(func() {
			label := i18n.T("node.local.offline")
			color := t.Danger
			if node.Reachable {
				label = i18n.T("node.local.online")
				color = t.Success
			}
			ui.Text(c, label).FontSize(12).Bold().TextColor(color)
			if node.Supervised {
				ui.Text(c, i18n.T("node.supervised")).FontSize(10).TextColor(t.TextMuted)
			}
		})
		if node.State != "" {
			ui.Text(c, i18n.T("node.state", node.State)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Protocol != "" {
			ui.Text(c, i18n.T("node.protocol", node.Protocol)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Version != "" {
			ui.Text(c, i18n.T("node.version", node.Version)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Reachable {
			wg := node.WGHandshake
			if wg == "" {
				wg = i18n.T("node.notEstablished")
			}
			ui.Text(c, i18n.T("node.wgHandshake", wg)).FontSize(11).TextColor(t.TextMuted)
		}
		if lease := node.LeaseSessionID; lease != "" {
			ui.Text(c, i18n.T("node.lease", lease)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.FencingToken > 0 {
			ui.Text(c, i18n.T("node.fencing", node.FencingToken)).FontSize(11).TextColor(t.TextMuted)
		}
		if node.Reachable && node.UptimeSeconds > 0 {
			ui.Text(c, i18n.T("node.uptime", formatUptime(node.UptimeSeconds))).FontSize(11).TextColor(t.TextMuted)
		}
		if node.AutostartEnabled || node.SupervisorPhase != "" {
			ui.Text(c, i18n.T("node.autostart", supervisorLabel(node))).FontSize(11).TextColor(t.TextMuted)
		}
		if node.LastError != "" {
			ui.Text(c, node.LastError).FontSize(10).TextColor(t.Danger).Wrap()
		}
		// A gave-up/exited supervisor stops restarting on its own; offer an
		// explicit retry that re-runs the existing start path.
		if node.SupervisorPhase == "gave-up" || node.SupervisorPhase == "exited" {
			ui.Button(c, i18n.T("node.restart")).OnClick(func() {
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
		return i18n.T("node.supervisor.starting")
	case "running":
		return i18n.T("node.supervisor.running")
	case "backoff":
		if node.Attempts > 0 {
			return i18n.T("node.supervisor.backoff", node.Attempts)
		}
		return i18n.T("node.supervisor.backoffNoAttempt")
	case "gave-up":
		return i18n.T("node.supervisor.gaveUp")
	case "exited":
		return i18n.T("node.supervisor.exited")
	case "auth-failed":
		return i18n.T("node.supervisor.authFailed")
	default:
		if node.AutostartEnabled {
			return i18n.T("node.supervisor.enabledWaiting")
		}
		return i18n.T("node.supervisor.disabled")
	}
}

func (s *Shell) offlineBanner(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Box(c).Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Warning).Children(func() {
		ui.Column(c).Gap(3).Children(func() {
			ui.Text(c, i18n.T("offline.title")).FontSize(12).Bold().TextColor(t.Warning)
			ui.Text(c, i18n.T("offline.body")).FontSize(11).TextColor(t.TextMuted).Wrap()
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
