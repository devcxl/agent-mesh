package views

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// rail is the 240 DIP flight-console rail: brand, workspace switcher, primary
// navigation, the live mesh section and the account footer.
func (s *Shell) rail(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Width(240).FillHeight().Background(t.Surface).
		BorderWidth(0, 1, 0, 0).BorderColor(t.Border).Children(func() {
		s.railBrand(c)
		s.workspaceSwitcher(c, st)
		s.railNav(c, st)
		ui.Box(c).Grow(1)
		s.liveMesh(c, st)
		s.railAccount(c, st)
	})
}

func (s *Shell) railBrand(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).FillWidth().Padding(14, 16).Gap(9).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Width(28).Height(28).Radius(8).Background(t.Accent).Children(func() {
			ui.Text(c, "AM").FontSize(11).Bold().TextColor(t.AccentText)
		})
		ui.Column(c).Gap(0).Children(func() {
			ui.Text(c, i18n.T("app.name")).FontSize(14).Bold().SingleLine()
			ui.Text(c, i18n.T("app.subtitle")).FontSize(10).TextColor(t.TextMuted).SingleLine()
		})
	})
	ui.Divider(c)
}

// workspaceSwitcher lists the signed-in user's workspaces as compact rows. It
// avoids a hidden menu so the active workspace is always visible in the rail.
func (s *Shell) workspaceSwitcher(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).FillWidth().Padding(10, 10).Gap(2).Children(func() {
		ui.Text(c, i18n.T("rail.workspace")).FontSize(9).TextColor(t.TextMuted).PaddingX(6)
		if len(st.Workspaces) == 0 {
			ui.Text(c, i18n.T("rail.noWorkspace")).FontSize(11).TextColor(t.TextMuted).PaddingX(6)
			return
		}
		for _, ws := range st.Workspaces {
			ws := ws
			active := ws.ID == st.CurrentWorkspace
			row := ui.Row(c).Key("ws-"+ws.ID).FillWidth().Padding(5, 7).Radius(6).
				AlignItems(ui.Center).Gap(6).Label(ws.Name).Role(ui.RoleButton)
			if active {
				row.Background(t.SurfaceHover)
			}
			row.OnClick(func() {
				if s.Actions != nil && !active {
					s.Actions.SelectWorkspace(ws.ID)
				}
			})
			row.Children(func() {
				name := ui.Text(c, ws.Name).FontSize(12).SingleLine().Grow(1)
				if active {
					name.Bold()
					ui.Text(c, "·").FontSize(12).TextColor(t.Accent)
				}
			})
			if active {
				// Paint the active marker as an inset accent bar.
				row.BorderWidth(0, 0, 0, 2).BorderColor(t.Accent)
			}
		}
	})
}

// railNav is the primary navigation. MyGo's Sidebar supplies keyboard
// navigation and the tree semantics; the rail provides the visual frame.
func (s *Shell) railNav(c *ui.Context, st app.State) {
	t := c.Theme()
	selected := string(st.Tab)
	ui.Sidebar(c, &selected, func() {
		ui.SidebarSection(c, i18n.T("rail.navigate"), nil, func() {
			items := []struct {
				tab   app.Tab
				label string
			}{
				{app.TabApprovals, i18n.T("nav.inbox")},
				{app.TabBoard, i18n.T("nav.board")},
				{app.TabSessions, i18n.T("nav.sessions")},
				{app.TabFiles, i18n.T("nav.files")},
				{app.TabTags, i18n.T("nav.tags")},
				{app.TabAdmin, i18n.T("nav.admin")},
				{app.TabSettings, i18n.T("nav.settings")},
			}
			for _, item := range items {
				ui.SidebarItem(c, string(item.tab), navIcon(string(item.tab)), item.label).Children(func() {
					if item.tab == app.TabApprovals && st.PendingApprovals > 0 {
						ui.Badge(c, i18n.FormatNumber(int64(st.PendingApprovals)))
					}
				})
			}
		})
	}).Width(240).Background(ui.Transparent)
	if selected != string(st.Tab) {
		if s.Actions != nil {
			s.Actions.SelectTab(app.Tab(selected))
		}
	}
	if st.Offline {
		ui.Text(c, i18n.T("rail.offline")).FontSize(9).TextColor(t.Warning).PaddingX(16).PaddingY(4)
	}
}

// liveMesh is the signature rail section: the local node plus the active and
// waiting sessions returned by ListSessions. Clicking a session opens its
// transcript; clicking the local node opens diagnostics in Settings.
func (s *Shell) liveMesh(c *ui.Context, st app.State) {
	t := c.Theme()
	sessions := st.Sessions.Live()
	now := time.Now()
	ui.Column(c).FillWidth().Padding(10, 10).Gap(4).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).PaddingX(6).Children(func() {
			ui.Text(c, i18n.T("rail.live")).FontSize(9).TextColor(t.TextMuted).Grow(1)
			if len(sessions) > 0 {
				ui.Badge(c, i18n.FormatNumber(int64(len(sessions))))
			}
		})
		node := ui.Row(c).Key("mesh-local-node").FillWidth().Padding(5, 7).Radius(6).
			AlignItems(ui.Center).Gap(7).Label(i18n.T("rail.localNode")).Role(ui.RoleButton)
		node.OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectTab(app.TabSettings)
			}
		})
		node.Children(func() {
			s.statusDot(c, nodeStateColor(st.Node, t))
			ui.Column(c).Gap(1).Grow(1).Children(func() {
				ui.Text(c, i18n.T("rail.localNode")).FontSize(11).SingleLine()
				ui.Text(c, localNodeDetail(st.Node)).FontSize(9).TextColor(t.TextMuted).SingleLine()
			})
		})
		for _, h := range st.Handoffs {
			h := h
			ui.Column(c).Key("handoff-"+h.SessionID).FillWidth().Padding(5, 7).Gap(2).Children(func() {
				ui.Text(c, i18n.T("handoff.row", shortID(h.SessionID), handoffPhaseLabel(h.Phase))).
					FontSize(10).TextColor(handoffPhaseColor(h.Phase, t)).SingleLine()
				if detail := handoffDetail(h); detail != "" {
					ui.Text(c, detail).FontSize(9).TextColor(t.TextMuted).Wrap()
				}
				if h.Phase == app.HandoffPhaseFailed && s.Actions != nil {
					ui.Button(c, i18n.T("handoff.retry")).OnClick(func() {
						s.Actions.RetryHandoff(h.SessionID)
					})
				}
			})
		}
		if len(sessions) == 0 {
			ui.Text(c, i18n.T("rail.noLive")).FontSize(10).TextColor(t.TextMuted).PaddingX(6).PaddingY(3)
			return
		}
		for _, session := range sessions {
			session := session
			row := ui.Row(c).Key("mesh-session-"+session.ID).FillWidth().Padding(5, 7).Radius(6).
				AlignItems(ui.Center).Gap(7).Label(sessionTitle(session)).Role(ui.RoleButton)
			row.OnClick(func() {
				if s.Actions != nil {
					s.Actions.OpenSession(session.ID)
				}
			})
			row.Children(func() {
				s.statusDot(c, sessionStatusColor(session.Status, t))
				ui.Column(c).Gap(1).Grow(1).Children(func() {
					ui.Text(c, sessionTitle(session)).FontSize(11).SingleLine()
					ui.Text(c, sessionMeta(session, now)).FontSize(9).TextColor(t.TextMuted).SingleLine()
				})
			})
		}
	})
}

func (s *Shell) railAccount(c *ui.Context, st app.State) {
	t := c.Theme()
	name := st.Account.DisplayName
	if name == "" {
		name = st.UserName
	}
	if name == "" {
		name = i18n.T("rail.account")
	}
	ui.Divider(c)
	ui.Column(c).FillWidth().Padding(10, 12).Gap(5).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Width(26).Height(26).Radius(999).Background(t.SurfaceHover).Children(func() {
				ui.Text(c, initials(name)).FontSize(10).Bold().TextColor(t.TextMuted)
			})
			ui.Column(c).Gap(1).Grow(1).Children(func() {
				ui.Text(c, name).FontSize(11).Bold().SingleLine()
				if st.Account.Email != "" {
					ui.Text(c, st.Account.Email).FontSize(9).TextColor(t.TextMuted).SingleLine()
				}
			})
		})
		if role := st.Account.RoleFor(st.CurrentWorkspace); role != "" {
			ui.Text(c, i18n.T("settings.account.role", membershipRoleLabel(role))).FontSize(9).TextColor(t.TextMuted)
		}
		ui.Button(c, i18n.T("nav.signOut")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.Logout()
			}
		})
	})
}

func (s *Shell) topbar(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Row(c).FillWidth().Height(56).PaddingX(18).Background(t.Surface).
		AlignItems(ui.Center).Gap(12).Children(func() {
		ui.Column(c).Gap(1).Children(func() {
			ui.Text(c, pageTitle(st.Tab)).FontSize(15).Bold().SingleLine()
			ui.Text(c, st.WorkspaceName(st.CurrentWorkspace)).FontSize(10).TextColor(t.TextMuted).SingleLine()
		})
		ui.Box(c).Grow(1)
		commandChip := ui.Row(c).Key("command-open").Padding(4, 10).Radius(8).
			Border(1, t.Border).Background(t.SurfaceHover).AlignItems(ui.Center).Gap(7).
			Label(i18n.T("command.open")).Role(ui.RoleButton).Focusable()
		commandChip.OnClick(func() { s.palette.Open = true })
		commandChip.Children(func() {
			ui.Icon(c, iconSearch).FontSize(13).TextColor(t.TextMuted)
			ui.Text(c, i18n.T("command.open")).FontSize(11).TextColor(t.TextMuted)
			ui.Text(c, ui.ShortcutText(ui.Cmd, ui.KeyK)).FontSize(10).TextColor(t.TextMuted)
		})
		refresh := ui.Row(c).Key("topbar-refresh").Padding(4, 8).Radius(8).
			AlignItems(ui.Center).Gap(6).Label(i18n.T("common.refresh")).Role(ui.RoleButton).Focusable()
		refresh.OnClick(func() {
			if s.Actions != nil {
				s.Actions.Refresh()
			}
		})
		refresh.Children(func() {
			ui.Icon(c, iconRefresh).FontSize(14).TextColor(t.Text)
			ui.Text(c, i18n.T("common.refresh")).FontSize(11)
		})
		ui.Row(c).Padding(3, 8).Radius(999).Background(t.SurfaceHover).
			AlignItems(ui.Center).Gap(6).Children(func() {
			label := i18n.T("connection.live")
			color := t.Success
			if st.Offline {
				label = i18n.T("connection.offline")
				color = t.Warning
			}
			ui.Box(c).Width(6).Height(6).Radius(999).Background(color)
			ui.Text(c, label).FontSize(10).Bold().TextColor(color)
		})
	})
	ui.Divider(c)
}

func (s *Shell) statusDot(c *ui.Context, color ui.Color) {
	ui.Box(c).Width(7).Height(7).Radius(999).Background(color).Shrink(0)
}

func sessionTitle(session hubclient.SessionSummary) string {
	if title := strings.TrimSpace(session.Title); title != "" {
		return title
	}
	return i18n.T("sessions.untitled", shortID(session.ID))
}

func sessionMeta(session hubclient.SessionSummary, now time.Time) string {
	parts := make([]string, 0, 2)
	if session.DeviceID != "" {
		parts = append(parts, i18n.T("sessions.device", shortID(session.DeviceID)))
	}
	if !session.UpdatedAt.IsZero() {
		parts = append(parts, i18n.FormatRelative(session.UpdatedAt, now))
	}
	if budget := sessionBudget(session); budget != "" {
		parts = append(parts, budget)
	}
	return strings.Join(parts, " · ")
}

func sessionStatusColor(status string, t *ui.Theme) ui.Color {
	switch strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(status)), "SESSION_STATUS_") {
	case "ACTIVE":
		return t.Success
	case "WAITING_APPROVAL":
		return t.Warning
	case "QUEUED":
		return t.Accent
	case "FAILED", "ABORTED":
		return t.Danger
	default:
		return t.TextMuted
	}
}

func nodeStateColor(node app.NodeState, t *ui.Theme) ui.Color {
	if node.Reachable {
		return t.Success
	}
	if node.SupervisorPhase != "" || node.LastError != "" {
		return t.Warning
	}
	return t.Danger
}

func handoffPhaseLabel(phase string) string {
	switch phase {
	case app.HandoffPhaseQueued:
		return i18n.T("handoff.phase.queued")
	case app.HandoffPhaseClaimed:
		return i18n.T("handoff.phase.claimed")
	case app.HandoffPhaseNodeStarted:
		return i18n.T("handoff.phase.nodeStarted")
	case app.HandoffPhaseRunning:
		return i18n.T("handoff.phase.running")
	case app.HandoffPhaseCompleted:
		return i18n.T("handoff.phase.completed")
	case app.HandoffPhaseFailed:
		return i18n.T("handoff.phase.failed")
	default:
		return phase
	}
}

func handoffPhaseColor(phase string, t *ui.Theme) ui.Color {
	switch phase {
	case app.HandoffPhaseFailed:
		return t.Danger
	case app.HandoffPhaseQueued:
		return t.Warning
	case app.HandoffPhaseRunning, app.HandoffPhaseCompleted:
		return t.Success
	default:
		return t.TextMuted
	}
}

func handoffDetail(h app.HandoffState) string {
	if h.Phase == app.HandoffPhaseFailed {
		label := h.Reason
		if key := "handoff.reason." + h.Reason; i18n.HasKey(key) {
			label = i18n.T(key)
		}
		if h.Message != "" {
			return i18n.T("handoff.failedDetail", label, h.Message)
		}
		return label
	}
	if h.Phase == app.HandoffPhaseQueued && h.Reason != "" {
		if key := "handoff.queue." + h.Reason; i18n.HasKey(key) {
			return i18n.T(key)
		}
		return i18n.T("handoff.queuedReason", h.Reason)
	}
	return ""
}

func localNodeDetail(node app.NodeState) string {
	if node.Reachable {
		if node.State != "" {
			return node.State
		}
		return i18n.T("node.local.online")
	}
	if node.SupervisorPhase != "" {
		return supervisorLabel(node)
	}
	return i18n.T("node.local.offline")
}

func initials(name string) string {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return "?"
	}
	first := []rune(fields[0])
	if len(first) == 0 {
		return "?"
	}
	out := strings.ToUpper(string(first[0]))
	if len(fields) > 1 {
		second := []rune(fields[len(fields)-1])
		if len(second) > 0 {
			out += strings.ToUpper(string(second[0]))
		}
	}
	return out
}
