package views

import (
	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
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
			ui.Text(c, "Agent Mesh").FontSize(26).Bold()
			ui.Text(c, "登录到 Hub").FontSize(13).TextColor(t.TextMuted)
			ui.Divider(c)
			ui.Field(c, "邮箱", func() {
				ui.TextInput(c, &s.loginEmail).Placeholder("you@example.com").Width(340)
			})
			ui.Field(c, "密码", func() {
				ui.TextInput(c, &s.loginPassword).Password().Width(340)
			})
			if st.LastError != "" {
				ui.Text(c, st.LastError).FontSize(11).TextColor(t.Danger).Wrap().Width(340)
			}
			loading := st.Phase == app.PhaseLoading
			if loading {
				ui.Row(c).Gap(8).Children(func() {
					ui.Spinner(c)
					ui.Text(c, "正在登录…").FontSize(12).TextColor(t.TextMuted)
				})
			}
			ui.PrimaryButton(c, "登录").Disabled(loading).OnClick(func() {
				if s.Actions == nil || loading {
					return
				}
				s.Actions.Login(s.loginEmail, s.loginPassword)
			})
			ui.Text(c, "登录令牌保存在系统凭据存储（或 0600 回退文件）中，并自动刷新。").FontSize(10).TextColor(t.TextMuted).Wrap().Width(340)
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
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		ui.Column(c).Width(480).FillHeight().Padding(28).Gap(10).Justify(ui.Center).Children(func() {
			ui.Text(c, "Agent Mesh").FontSize(26).Bold()
			ui.Text(c, "配置 Hub 地址").FontSize(13).TextColor(t.TextMuted)
			ui.Divider(c)
			ui.Text(c, "首次启动需要指定 Hub 控制面地址，例如 https://hub.example.com。").FontSize(11).TextColor(t.TextMuted).Wrap().Width(400)
			ui.Field(c, "Hub URL", func() {
				ui.TextInput(c, &s.hubURL).Placeholder("https://hub.example.com").Width(400)
			})
			if s.setupErr != "" {
				ui.Text(c, s.setupErr).FontSize(11).TextColor(t.Danger).Wrap().Width(400)
			}
			ui.PrimaryButton(c, "保存并继续").OnClick(func() {
				if s.Actions == nil {
					return
				}
				s.setupErr = s.Actions.ConfigureHub(s.hubURL)
			})
			if st.LastError != "" {
				ui.Text(c, st.LastError).FontSize(11).TextColor(t.Danger).Wrap().Width(400)
			}
			ui.Divider(c)
			s.nodeStatus(c, st.Node)
		})
		ui.Box(c).Grow(1)
	})
}
