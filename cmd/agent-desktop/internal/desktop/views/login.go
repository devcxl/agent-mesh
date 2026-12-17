package views

import (
	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func (s *Shell) loginView(c *ui.Context, st app.State) {
	if st.Phase == app.PhaseSetup {
		s.hubSetupView(c, st)
		return
	}
	t := c.Theme()
	if s.hubURL == "" {
		s.hubURL = st.HubURL
	}
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		ui.Column(c).Width(420).FillHeight().Padding(28).Gap(10).Justify(ui.Center).Children(func() {
			ui.Text(c, i18n.T("app.name")).FontSize(26).Bold()
			ui.Text(c, i18n.T("login.title")).FontSize(13).TextColor(t.TextMuted)
			if st.HubURL != "" {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, i18n.T("login.hubURL", st.HubURL)).FontSize(10).TextColor(t.TextMuted).SingleLine().Grow(1)
					ui.Button(c, i18n.T("login.changeHub")).OnClick(func() {
						if s.Actions != nil {
							s.hubURL = st.HubURL
							s.setupErr = ""
							s.Actions.OpenHubSetup()
						}
					})
				})
			}
			ui.Divider(c)
			loading := st.Phase == app.PhaseLoading
			submitLogin := func() {
				if s.Actions == nil || loading {
					return
				}
				s.Actions.Login(s.loginEmail, s.loginPassword)
			}
			ui.Field(c, i18n.T("login.email"), func() {
				ui.TextInput(c, &s.loginEmail).Placeholder(i18n.T("login.emailPlaceholder")).Width(340).
					OnTextKey(func(k ui.TextKey) bool {
						if k.Key != ui.KeyEnter || k.Mods != 0 {
							return false
						}
						s.loginEmail = k.Text()
						submitLogin()
						return true
					})
			})
			ui.Field(c, i18n.T("login.password"), func() {
				ui.TextInput(c, &s.loginPassword).Password().Width(340).
					OnTextKey(func(k ui.TextKey) bool {
						if k.Key != ui.KeyEnter || k.Mods != 0 {
							return false
						}
						s.loginPassword = k.Text()
						submitLogin()
						return true
					})
			})
			if st.LastError != "" {
				ui.Text(c, st.LastError).FontSize(11).TextColor(t.Danger).Wrap().Width(340)
			}
			if loading {
				ui.Row(c).Gap(8).Children(func() {
					ui.Spinner(c)
					ui.Text(c, i18n.T("login.loading")).FontSize(12).TextColor(t.TextMuted)
				})
			}
			ui.PrimaryButton(c, i18n.T("login.submit")).Disabled(loading).OnClick(submitLogin)
			ui.Text(c, i18n.T("login.storageNote")).FontSize(10).TextColor(t.TextMuted).Wrap().Width(340)
			ui.Divider(c)
			s.nodeStatus(c, st.Node)
		})
		ui.Box(c).Grow(1)
	})
}

// hubSetupView is the first-run screen when no Hub URL was supplied on the
// command line. It replaces the old os.Exit(2), so double-click launches work.
func (s *Shell) hubSetupView(c *ui.Context, st app.State) {
	t := c.Theme()
	if s.hubURL == "" {
		s.hubURL = st.HubURL
	}
	submitSetup := func() {
		if s.Actions == nil {
			return
		}
		s.setupErr = s.Actions.ConfigureHub(s.hubURL)
	}
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		ui.Column(c).Width(480).FillHeight().Padding(28).Gap(10).Justify(ui.Center).Children(func() {
			ui.Text(c, i18n.T("app.name")).FontSize(26).Bold()
			ui.Text(c, i18n.T("setup.title")).FontSize(13).TextColor(t.TextMuted)
			ui.Divider(c)
			ui.Text(c, i18n.T("setup.body")).FontSize(11).TextColor(t.TextMuted).Wrap().Width(400)
			ui.Field(c, i18n.T("setup.hubURL"), func() {
				ui.TextInput(c, &s.hubURL).Placeholder(i18n.T("setup.urlPlaceholder")).Width(400).
					OnTextKey(func(k ui.TextKey) bool {
						if k.Key != ui.KeyEnter || k.Mods != 0 {
							return false
						}
						s.hubURL = k.Text()
						submitSetup()
						return true
					})
			})
			if s.setupErr != "" {
				ui.Text(c, s.setupErr).FontSize(11).TextColor(t.Danger).Wrap().Width(400)
			}
			ui.PrimaryButton(c, i18n.T("setup.save")).OnClick(submitSetup)
			if st.LastError != "" {
				ui.Text(c, st.LastError).FontSize(11).TextColor(t.Danger).Wrap().Width(400)
			}
			ui.Divider(c)
			s.nodeStatus(c, st.Node)
		})
		ui.Box(c).Grow(1)
	})
}
