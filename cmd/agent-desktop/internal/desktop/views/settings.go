package views

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/internal/nodelocal"
)

// settingsView is the real settings screen: language, appearance, account,
// hub/node, notifications, passkeys and diagnostics.
func (s *Shell) settingsView(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(980).Gap(12).Children(func() {
			if s.settingsNotice != "" {
				color := t.Danger
				if s.settingsNoticeInfo {
					color = t.TextMuted
				}
				ui.Text(c, s.settingsNotice).FontSize(10).TextColor(color).Wrap()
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
				ui.Text(c, label).FontSize(10).TextColor(t.TextMuted).Width(200)
				ui.Text(c, value).FontSize(11).Grow(1).Wrap()
			})
		}
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("settings.hub.url")).FontSize(10).TextColor(t.TextMuted).Width(200)
			ui.Text(c, st.HubURL).FontSize(11).Grow(1).Wrap()
			ui.Button(c, i18n.T("settings.hub.change")).OnClick(func() {
				if s.Actions != nil {
					s.hubURL = st.HubURL
					s.setupErr = ""
					s.Actions.OpenHubSetup()
				}
			})
		})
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

		desired := nodeSettingsForDisplay(st.Node)
		// Local node mode/effective state and the persisted intent are shown
		// separately so a pending change can never look like it already took
		// effect on the running process.
		running := i18n.T("settings.node.notRunning")
		if st.Node.Reachable {
			if st.Node.Daemon {
				running = i18n.T("settings.node.modeDaemonMax", st.Node.MaxSessions)
			} else {
				running = i18n.T("settings.node.single")
			}
		}
		row(i18n.T("settings.node.mode"), nodeModeSummary(desired))
		row(i18n.T("settings.node.running"), running)
		if st.Node.Daemon {
			row(i18n.T("settings.node.sessions"), fmt.Sprintf("%d/%d", st.Node.ActiveSessions, st.Node.MaxSessions))
		}
		configValue := st.Node.ConfigPath
		if configValue == "" {
			configValue = i18n.T("settings.node.configMissing")
		} else if st.Node.ConfigSource != "" {
			configValue = fmt.Sprintf("%s (%s)", configValue, nodeConfigSourceLabel(st.Node.ConfigSource))
		}
		row(i18n.T("settings.node.configPath"), configValue)

		if st.Node.ConfigSource == nodelocal.ConfigSourceSystem {
			ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Background).Border(1, t.Border).Children(func() {
				ui.Column(c).Gap(3).Children(func() {
					ui.Text(c, i18n.T("settings.node.systemServiceTitle")).FontSize(11).Bold()
					ui.Text(c, i18n.T("settings.node.systemServiceDesc")).FontSize(10).TextColor(t.TextMuted).Wrap()
				})
			})
		} else if st.Node.ConfigPath == "" && !st.Node.Reachable {
			setupCmd := buildNodeSetupCommand(st.HubURL, st.CurrentWorkspace)
			ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Background).Border(1, t.Border).Children(func() {
				ui.Column(c).Gap(6).Children(func() {
					ui.Text(c, i18n.T("settings.node.setupTitle")).FontSize(11).Bold()
					ui.Text(c, i18n.T("settings.node.setupDesc")).FontSize(10).TextColor(t.TextMuted).Wrap()
					ui.Text(c, setupCmd).FontSize(10).Wrap()
					ui.Row(c).Gap(8).Wrap().Children(func() {
						ui.Button(c, i18n.T("settings.node.copySetup")).OnClick(func() {
							c.WriteClipboard(setupCmd)
							s.settingsNotice = i18n.T("settings.node.setupCopied")
							s.settingsNoticeInfo = true
						})
						if !st.Node.SetupBusy && (st.SystemAdmin() || st.AdminWorkspaceAdmin()) && st.CurrentWorkspace != "" {
							ui.Button(c, i18n.T("settings.node.setupAction")).OnClick(func() {
								if s.Actions == nil {
									return
								}
								if err := s.Actions.SetupLocalNode(); err != nil {
									s.settingsNotice = err.Error()
									s.settingsNoticeInfo = false
									return
								}
								s.settingsNotice = i18n.T("settings.node.setupStarted")
								s.settingsNoticeInfo = true
							})
						}
					})
					if st.Node.SetupErr != "" {
						ui.Text(c, st.Node.SetupErr).FontSize(10).TextColor(t.Danger).Wrap()
					} else if st.Node.SetupNotice != "" {
						ui.Text(c, st.Node.SetupNotice).FontSize(10).TextColor(t.Success).Wrap()
					}
				})
			})
		}

		if st.Node.RestartRequired {
			ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Background).Border(1, t.Warning).Children(func() {
				ui.Column(c).Gap(3).Children(func() {
					ui.Text(c, i18n.T("settings.node.restartRequired")).FontSize(11).Bold().TextColor(t.Warning)
					detail := i18n.T("settings.node.restartRequiredExternal")
					if st.Node.RestartReason == app.RestartReasonApplyFailed {
						detail = i18n.T("settings.node.restartRequiredApplyFailed")
					}
					ui.Text(c, detail).FontSize(10).TextColor(t.TextMuted).Wrap()
					ui.Text(c, i18n.T("settings.node.willApply", nodeModeSummary(desired))).FontSize(10).TextColor(t.TextMuted).Wrap()
				})
			})
		}
		if st.Node.SupervisorPhase == "restarting" {
			ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Background).Border(1, t.Border).Children(func() {
				ui.Column(c).Gap(3).Children(func() {
					ui.Text(c, i18n.T("settings.node.applying")).FontSize(11).Bold().TextColor(t.TextMuted)
					ui.Text(c, i18n.T("settings.node.applyingDetail", nodeModeSummary(desired))).FontSize(10).TextColor(t.TextMuted).Wrap()
				})
			})
		}

		apply := func(next app.NodeSettings) {
			if s.Actions == nil {
				return
			}
			if err := s.Actions.SetNodeSettings(next); err != nil {
				s.settingsNotice = err.Error()
				return
			}
			s.settingsNotice = ""
		}

		autostart := desired.Autostart
		ui.Toggle(c, &autostart, i18n.T("settings.node.autostart")).Width(340).OnChange(func() {
			next := desired
			next.Autostart = autostart
			apply(next)
		})

		modeIdx := 0
		if desired.Mode == app.NodeModeDaemon {
			modeIdx = 1
		}
		ui.Segmented(c, &modeIdx,
			i18n.T("settings.node.modeSingleOption"),
			i18n.T("settings.node.modeDaemonOption"),
		).Width(360).OnChange(func() {
			next := desired
			if modeIdx == 1 {
				next.Mode = app.NodeModeDaemon
			} else {
				next.Mode = app.NodeModeSingle
			}
			apply(next)
		})

		maxSessions := float64(desired.MaxSessions)
		ui.Field(c, i18n.T("settings.node.maxSessions"), func() {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Stepper(c, &maxSessions, 1, app.MaxNodeSessions, 1).
					Label(i18n.T("settings.node.maxSessions")).
					OnChange(func() {
						next := desired
						next.MaxSessions = int(maxSessions + 0.5)
						apply(next)
					})
				ui.Text(c, fmt.Sprintf("%d", desired.MaxSessions)).FontSize(11).TextColor(t.TextMuted)
			})
		})

		if !s.nodeBinInit && s.Actions != nil {
			s.nodeBinInput = s.Actions.NodeBin()
			s.nodeBinInit = true
		}
		ui.Field(c, i18n.T("settings.node.bin"), func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.TextInput(c, &s.nodeBinInput).Placeholder(i18n.T("settings.node.binPlaceholder")).Width(320)
				ui.Button(c, i18n.T("settings.node.saveBin")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					if err := s.Actions.SetNodeBin(s.nodeBinInput); err != nil {
						s.settingsNotice = err.Error()
						s.settingsNoticeInfo = false
						return
					}
					s.settingsNotice = i18n.T("settings.node.binSaved")
					s.settingsNoticeInfo = true
				})
				ui.Button(c, i18n.T("settings.node.autoDetectBin")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					detected := s.Actions.DetectNodeBin()
					if detected == "" {
						s.settingsNotice = i18n.T("settings.node.binNotFound")
						s.settingsNoticeInfo = false
						return
					}
					s.nodeBinInput = detected
					if err := s.Actions.SetNodeBin(detected); err != nil {
						s.settingsNotice = err.Error()
						s.settingsNoticeInfo = false
						return
					}
					s.settingsNotice = i18n.T("settings.node.binSaved")
					s.settingsNoticeInfo = true
				})
			})
		})

		ui.Text(c, i18n.T("settings.node.daemonHelp")).FontSize(10).TextColor(t.TextMuted).Wrap()
		externalRunning := st.Node.Reachable && !st.Node.Supervised
		ui.Button(c, i18n.T("node.restart")).Width(220).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RestartNode()
			}
			if externalRunning {
				s.settingsNotice = i18n.T("settings.node.restartExternalError")
				s.settingsNoticeInfo = false
			} else if !desired.Autostart {
				s.settingsNotice = i18n.T("settings.node.restartNeedsAutostart")
				s.settingsNoticeInfo = false
			}
		})
	})
}

func nodeSettingsForDisplay(node app.NodeState) app.NodeSettings {
	desired := app.NodeSettings{
		Autostart:   node.DesiredAutostart,
		Mode:        node.DesiredMode,
		MaxSessions: node.DesiredMaxSessions,
	}
	if desired.Mode == "" {
		if node.DaemonConfigured || node.Daemon {
			desired.Mode = app.NodeModeDaemon
		} else {
			desired.Mode = app.NodeModeSingle
		}
	}
	if desired.MaxSessions < 1 {
		if node.ConfiguredMaxSessions > 0 {
			desired.MaxSessions = node.ConfiguredMaxSessions
		} else if node.Daemon && node.MaxSessions > 0 {
			desired.MaxSessions = node.MaxSessions
		} else {
			desired.MaxSessions = app.DefaultNodeMaxSessions
		}
	}
	return desired
}

func nodeModeSummary(settings app.NodeSettings) string {
	if settings.Mode == app.NodeModeDaemon {
		return i18n.T("settings.node.modeDaemonMax", settings.MaxSessions)
	}
	return i18n.T("settings.node.modeSingle")
}

func nodeConfigSourceLabel(source string) string {
	switch source {
	case nodelocal.ConfigSourceSystem:
		return i18n.T("settings.node.configSource.system")
	case nodelocal.ConfigSourceEnv:
		return i18n.T("settings.node.configSource.env")
	case nodelocal.ConfigSourceUser:
		return i18n.T("settings.node.configSource.user")
	default:
		return source
	}
}

func buildNodeSetupCommand(hubURL, workspaceID string) string {
	parts := []string{"agent-node", "setup"}
	if strings.TrimSpace(hubURL) != "" {
		parts = append(parts, "--hub", strings.TrimSpace(hubURL))
	}
	if strings.TrimSpace(workspaceID) != "" {
		parts = append(parts, "--workspace", strings.TrimSpace(workspaceID))
	}
	parts = append(parts, "--no-worktree")
	return strings.Join(parts, " ")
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
