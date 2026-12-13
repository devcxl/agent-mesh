package views

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// settingsView is the real settings screen: language, appearance, account,
// hub/node, notifications, passkeys and diagnostics.
func (s *Shell) settingsView(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(980).Gap(12).Children(func() {
			if s.settingsNotice != "" {
				ui.Text(c, s.settingsNotice).FontSize(10).TextColor(t.Danger).Wrap()
			}
			s.settingsLanguage(c, st)
			s.settingsAppearance(c, st)
			s.settingsAccount(c, st)
			s.settingsHub(c, st)
			s.settingsNotifications(c, st)
			s.settingsPasskeys(c, st)
			s.settingsDiagnostics(c, st)
		})
	})
}

func settingsSection(c *ui.Context, title, help string, body func()) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(12, 14).Radius(12).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			ui.Text(c, title).FontSize(12).Bold()
			if help != "" {
				ui.Text(c, help).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			body()
		})
	})
}

func (s *Shell) settingsLanguage(c *ui.Context, st app.State) {
	settingsSection(c, i18n.T("settings.language"), i18n.T("settings.language.help"), func() {
		locales := []string{i18n.ZhCN, i18n.En, "system"}
		labels := []string{
			i18n.T("settings.language.zh"),
			i18n.T("settings.language.en"),
			i18n.T("settings.language.system"),
		}
		idx := 2
		switch st.LocalePreference {
		case i18n.ZhCN:
			idx = 0
		case i18n.En:
			idx = 1
		}
		ui.Segmented(c, &idx, labels...).Width(320).OnChange(func() {
			if s.Actions == nil {
				return
			}
			if err := s.Actions.SetLocale(locales[idx]); err != nil {
				s.settingsNotice = err.Error()
				return
			}
			s.settingsNotice = ""
		})
		ui.Text(c, i18n.T("settings.language.current", st.Locale)).
			FontSize(10).TextColor(c.Theme().TextMuted)
	})
}

func (s *Shell) settingsAppearance(c *ui.Context, st app.State) {
	settingsSection(c, i18n.T("settings.appearance"), i18n.T("settings.appearance.help"), func() {
		prefs := []string{"light", "dark", "system"}
		labels := []string{
			i18n.T("settings.appearance.light"),
			i18n.T("settings.appearance.dark"),
			i18n.T("settings.appearance.system"),
		}
		idx := 2
		switch st.Theme {
		case "light":
			idx = 0
		case "dark":
			idx = 1
		}
		ui.Segmented(c, &idx, labels...).Width(280).OnChange(func() {
			if s.Actions != nil {
				s.Actions.SetTheme(prefs[idx])
			}
		})
	})
}

func (s *Shell) settingsAccount(c *ui.Context, st app.State) {
	settingsSection(c, i18n.T("settings.account"), "", func() {
		t := c.Theme()
		row := func(label, value string) {
			ui.Row(c).FillWidth().Gap(12).Children(func() {
				ui.Text(c, label).FontSize(10).TextColor(t.TextMuted).Width(120)
				shown := value
				if shown == "" {
					shown = i18n.T("settings.unknown")
				}
				ui.Text(c, shown).FontSize(11).Grow(1)
			})
		}
		row(i18n.T("settings.account.email"), st.Account.Email)
		row(i18n.T("settings.account.name"), st.Account.DisplayName)
		role := st.Account.RoleFor(st.CurrentWorkspace)
		if role == "" {
			role = st.Account.SystemRole
		}
		row(i18n.T("settings.account.roleLabel"), membershipRoleLabel(role))
		ui.Row(c).Gap(8).Children(func() {
			ui.Button(c, i18n.T("settings.account.refresh")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshAccount()
				}
			})
			ui.Button(c, i18n.T("nav.signOut")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.Logout()
				}
			})
		})
	})
}

func (s *Shell) settingsHub(c *ui.Context, st app.State) {
	settingsSection(c, i18n.T("settings.hub"), i18n.T("settings.hub.help"), func() {
		t := c.Theme()
		row := func(label, value string) {
			ui.Row(c).FillWidth().Gap(12).Children(func() {
				ui.Text(c, label).FontSize(10).TextColor(t.TextMuted).Width(120)
				ui.Text(c, value).FontSize(11).Grow(1).Wrap()
			})
		}
		row(i18n.T("settings.hub.url"), st.HubURL)
		state := i18n.T("connection.live")
		if st.Offline {
			state = i18n.T("connection.offline")
		}
		row(i18n.T("settings.hub.connection"), state)
		build := st.BuildVersion
		if build == "" {
			build = i18n.T("settings.unknown")
		}
		row(i18n.T("settings.hub.build"), build)
		nodeVersion := st.Node.Version
		if nodeVersion == "" {
			nodeVersion = i18n.T("settings.unknown")
		}
		row(i18n.T("settings.hub.nodeVersion"), nodeVersion)
		mode := i18n.T("settings.node.single")
		if st.Node.Daemon || st.Node.DaemonConfigured {
			mode = i18n.T("settings.node.daemon")
		}
		row(i18n.T("settings.node.mode"), mode)
		if st.Node.Daemon {
			row(i18n.T("settings.node.sessions"), fmt.Sprintf("%d/%d", st.Node.ActiveSessions, st.Node.MaxSessions))
		}
		ui.Text(c, i18n.T("settings.node.daemonHelp")).FontSize(10).TextColor(t.TextMuted).Wrap()
		ui.Button(c, i18n.T("node.restart")).Width(220).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RestartNode()
			}
		})
	})
}

func (s *Shell) settingsNotifications(c *ui.Context, st app.State) {
	settingsSection(c, i18n.T("settings.notifications"), i18n.T("settings.notifications.help"), func() {
		enabled := st.NotificationsEnabled
		ui.Toggle(c, &enabled, i18n.T("settings.notifications.toggle")).Width(280).OnChange(func() {
			if s.Actions != nil {
				s.Actions.SetNotifications(enabled)
			}
		})
		ui.Text(c, i18n.T("settings.notifications.webPush")).
			FontSize(10).TextColor(c.Theme().TextMuted).Wrap()
	})
}

func (s *Shell) settingsPasskeys(c *ui.Context, st app.State) {
	settingsSection(c, i18n.T("settings.passkeys"), i18n.T("settings.passkeys.help"), func() {
		t := c.Theme()
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Button(c, i18n.T("settings.passkeys.refresh")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshPasskeys()
				}
			})
			if st.Passkeys.Loading {
				ui.Spinner(c)
			}
			if !st.Passkeys.LoadedAt.IsZero() {
				ui.Text(c, i18n.T("settings.passkeys.loaded", i18n.FormatTimeOfDay(st.Passkeys.LoadedAt))).
					FontSize(9).TextColor(t.TextMuted)
			}
		})
		if st.Passkeys.Err != "" {
			ui.Text(c, st.Passkeys.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if len(st.Passkeys.Items) == 0 {
			if !st.Passkeys.Loading {
				ui.Text(c, i18n.T("settings.passkeys.empty")).FontSize(10).TextColor(t.TextMuted)
			}
		} else {
			for _, passkey := range st.Passkeys.Items {
				passkey := passkey
				row := ui.Row(c).Key("passkey-"+passkey.ID).FillWidth().Padding(6, 8).Radius(8).
					Background(t.Background).Border(1, t.Border).AlignItems(ui.Center).Gap(8)
				row.Children(func() {
					ui.Column(c).Gap(1).Grow(1).Children(func() {
						label := passkey.Label
						if label == "" {
							label = i18n.T("settings.passkeys.defaultLabel")
						}
						ui.Text(c, label).FontSize(11).Bold().SingleLine()
						meta := passkeyMeta(passkey)
						if meta != "" {
							ui.Text(c, meta).FontSize(9).TextColor(t.TextMuted).SingleLine()
						}
					})
					ui.Button(c, i18n.T("settings.passkeys.remove")).OnClick(func() {
						if s.Actions != nil {
							s.Actions.DeletePasskey(passkey.ID)
						}
					})
				})
			}
		}
		ui.Text(c, i18n.T("settings.passkeys.webRegistration")).
			FontSize(10).TextColor(t.TextMuted).Wrap()
	})
}

func (s *Shell) settingsDiagnostics(c *ui.Context, st app.State) {
	t := c.Theme()
	settingsSection(c, i18n.T("settings.diagnostics"), "", func() {
		s.nodeStatus(c, st.Node)
		if st.LastError != "" {
			ui.Text(c, i18n.T("settings.diagnostics.lastError", st.LastError)).
				FontSize(10).TextColor(t.Danger).Wrap()
		}
		if !st.UpdatedAt.IsZero() {
			ui.Text(c, i18n.T("settings.diagnostics.updated", i18n.FormatShortDateTimeSeconds(st.UpdatedAt.Local()))).
				FontSize(9).TextColor(t.TextMuted)
		}
	})
}

func passkeyMeta(passkey app.Passkey) string {
	parts := make([]string, 0, 2)
	if !passkey.CreatedAt.IsZero() {
		parts = append(parts, i18n.T("settings.passkeys.created", i18n.FormatDate(passkey.CreatedAt.Local())))
	}
	if !passkey.LastUsedAt.IsZero() {
		parts = append(parts, i18n.T("settings.passkeys.lastUsed", i18n.FormatRelative(passkey.LastUsedAt, time.Now())))
	}
	if len(passkey.Transports) > 0 {
		parts = append(parts, strings.Join(passkey.Transports, ", "))
	}
	return strings.Join(parts, " · ")
}

func membershipRoleLabel(role string) string {
	switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(role, "WORKSPACE_ROLE_"))) {
	case "owner":
		return i18n.T("role.owner")
	case "admin":
		return i18n.T("role.admin")
	case "member":
		return i18n.T("role.member")
	case "viewer":
		return i18n.T("role.viewer")
	case "":
		return i18n.T("settings.unknown")
	default:
		return role
	}
}
