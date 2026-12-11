package views

import (
	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// View is the MyGo content function passed to ui.View.
func (s *Shell) View(c *ui.Context) {
	st := s.state()
	s.syncLoginPassword(st.Phase)
	t := c.Theme()
	if st.Phase != app.PhaseReady {
		if s.workspaceInit {
			s.resetWorkspaceScoped()
			s.workspaceInit = false
			s.lastWorkspace = ""
		}
		s.loginView(c, st)
		return
	}
	if s.hubURL == "" {
		s.hubURL = st.HubURL
	}
	if !s.workspaceInit {
		s.workspaceInit = true
		s.lastWorkspace = st.CurrentWorkspace
	} else if st.CurrentWorkspace != s.lastWorkspace {
		s.resetWorkspaceScoped()
		s.lastWorkspace = st.CurrentWorkspace
	}
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		s.sidebar(c, st)
		ui.Column(c).Grow(1).FillHeight().Padding(18).Gap(12).Children(func() {
			s.header(c, st)
			if st.Offline {
				s.offlineBanner(c, st)
			} else if st.Banner != "" {
				ui.Box(c).Padding(8, 12).Radius(6).Background(t.Surface).Children(func() {
					ui.Text(c, st.Banner).FontSize(12).TextColor(t.Warning).Wrap()
				})
			}
			switch st.Tab {
			case app.TabSessions:
				s.sessionView(c, st)
			case app.TabApprovals:
				s.approvalsView(c, st)
			case app.TabTags:
				s.tagsView(c, st)
			default:
				s.boardView(c, st)
			}
		})
	})
}

// syncLoginPassword decides, once per View, whether the buffered login
// password may be dropped. The login form is shown in every non-ready phase,
// so clearing on "not ready" wiped the field mid-edit and made the password
// impossible to type. The secret is only dropped when it is no longer needed:
// when authentication succeeds, and when an authenticated session ends
// (logout/setup). A failed login goes back to the form with the password
// intact so the user can correct it.
func (s *Shell) syncLoginPassword(phase app.Phase) {
	prev := s.lastPhase
	s.lastPhase = phase
	if s.loginPassword == "" {
		return
	}
	if phase == app.PhaseReady || prev == app.PhaseReady {
		s.loginPassword = ""
	}
}

func (s *Shell) header(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).Children(func() {
		ui.Column(c).Grow(1).Children(func() {
			title := i18n.T("nav.board")
			switch st.Tab {
			case app.TabSessions:
				title = i18n.T("nav.sessions")
			case app.TabApprovals:
				title = i18n.T("nav.approvals")
			case app.TabTags:
				title = i18n.T("nav.tags")
			}
			ui.Text(c, title).FontSize(20).Bold()
			ui.Text(c, st.WorkspaceName(st.CurrentWorkspace)).FontSize(11).TextColor(t.TextMuted)
		})
		ui.Button(c, i18n.T("common.refresh")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.Refresh()
			}
		})
		ui.Button(c, i18n.T("nav.signOut")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.Logout()
			}
		})
	})
	idx := 0
	switch st.Tab {
	case app.TabSessions:
		idx = 1
	case app.TabApprovals:
		idx = 2
	case app.TabTags:
		idx = 3
	}
	ui.Segmented(c, &idx, i18n.T("nav.board"), i18n.T("nav.sessions"), i18n.T("nav.approvals"), i18n.T("nav.tags")).OnChange(func() {
		if s.Actions == nil {
			return
		}
		switch idx {
		case 1:
			s.Actions.SelectTab(app.TabSessions)
		case 2:
			s.Actions.SelectTab(app.TabApprovals)
		case 3:
			s.Actions.SelectTab(app.TabTags)
		default:
			s.Actions.SelectTab(app.TabBoard)
		}
	})
}
