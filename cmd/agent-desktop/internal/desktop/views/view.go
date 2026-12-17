package views

import (
	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/theme"
)

// View is the MyGo content function passed to ui.View.
func (s *Shell) View(c *ui.Context) {
	st := s.state()
	s.syncLoginPassword(st.Phase)
	// Resolve the flight theme before anything is built. For the system
	// preference this reads the appearance MyGo resolved for the frame.
	theme.Apply(c, st.Theme)
	t := c.Theme()
	c.OnWindowShortcut(ui.Cmd, ui.KeyK, func() { s.palette.Open = true })
	c.OnWindowShortcut(0, ui.KeyEscape, func() {
		if s.palette.Open {
			s.palette.Open = false
			return
		}
		if s.previewOpen {
			s.previewOpen = false
			if s.Actions != nil {
				s.Actions.ClosePreview()
			}
			return
		}
		if s.approvalDraft != nil {
			s.approvalDraft = nil
			return
		}
		if s.createOpen {
			s.createOpen = false
		}
	})

	if st.Phase != app.PhaseReady {
		if s.workspaceInit {
			s.resetWorkspaceScoped()
			s.workspaceInit = false
			s.lastWorkspace = ""
		}
		s.loginView(c, st)
		s.commandPalette(c, st)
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
		s.rail(c, st)
		ui.Column(c).Grow(1).FillHeight().Children(func() {
			s.topbar(c, st)
			ui.Column(c).Grow(1).Padding(18).Gap(12).Children(func() {
				if st.Offline {
					s.offlineBanner(c, st)
				} else if st.Banner != "" {
					ui.Box(c).Padding(8, 12).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
						ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, st.Banner).FontSize(12).TextColor(t.Warning).Wrap().Grow(1)
							ui.Button(c, i18n.T("common.dismiss")).OnClick(func() {
								if s.Actions != nil {
									s.Actions.DismissBanner()
								}
							})
						})
					})
				}
				switch st.Tab {
				case app.TabSessions:
					s.sessionsView(c, st)
				case app.TabFiles:
					s.filesView(c, st)
				case app.TabApprovals:
					s.approvalsView(c, st)
				case app.TabTags:
					s.tagsView(c, st)
				case app.TabAdmin:
					s.adminView(c, st)
				case app.TabSettings:
					s.settingsView(c, st)
				default:
					s.boardView(c, st)
				}
			})
		})
	})
	s.attachmentPreview(c, st)
	s.commandPalette(c, st)
}

// pageTitle is the top context bar's title for the active view.
func pageTitle(tab app.Tab) string {
	switch tab {
	case app.TabSessions:
		return i18n.T("nav.sessions")
	case app.TabFiles:
		return i18n.T("nav.files")
	case app.TabApprovals:
		return i18n.T("nav.approvals")
	case app.TabTags:
		return i18n.T("nav.tags")
	case app.TabAdmin:
		return i18n.T("nav.admin")
	case app.TabSettings:
		return i18n.T("nav.settings")
	default:
		return i18n.T("nav.board")
	}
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
