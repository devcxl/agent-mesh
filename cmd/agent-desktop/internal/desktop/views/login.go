package views

import (
	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

func (s *Shell) loginView(c *ui.Context, st app.State) {
	t := c.Theme()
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
