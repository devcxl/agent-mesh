package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminNotifications manages per-user generic notification channels and the
// durable delivery history. Channel config is rendered as plain text (never
// HTML) and the optional secret is write-only. Delivery rows only expose the
// masked recipient hint and a redacted error; config, endpoints, chat ids,
// email addresses and secrets are never rendered.
func (s *Shell) adminNotifications(c *ui.Context, st app.State) {
	s.adminNotificationChannels(c, st)
	s.adminNotificationHistory(c, st)
}

func (s *Shell) adminNotificationChannels(c *ui.Context, st app.State) {
	t := c.Theme()

	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, i18n.T("admin.notifications.title")).FontSize(12).Bold()
			ui.Text(c, i18n.T("admin.notifications.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		})
		if !s.adminChannelOpen {
			ui.Button(c, i18n.T("admin.notifications.new")).OnClick(func() {
				s.adminChannelOpen = true
				s.adminChannelType = 0
				s.adminChannelName = ""
				s.adminChannelConfig = ""
				s.adminChannelSecret = ""
				s.adminChannelDeviceID = ""
				s.adminChannelEnabled = true
			})
		}
	})
	if s.adminChannelOpen {
		s.adminChannelForm(c)
	}

	// Shared test message fields; per-channel buttons send these values.
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.notifications.testTitle"), func() {
			ui.TextInput(c, &s.adminChannelTestTitle).Width(220)
		})
		ui.Field(c, i18n.T("admin.notifications.testBody"), func() {
			ui.TextInput(c, &s.adminChannelTestBody).Width(320)
		})
	})
	if test := st.Admin.NotificationTest; test != nil {
		if test.Delivered {
			ui.Text(c, i18n.T("admin.notifications.delivered")).FontSize(10).TextColor(t.Success).Wrap()
		} else {
			ui.Text(c, i18n.T("admin.notifications.testFailed", test.ErrorMessage)).
				FontSize(10).TextColor(t.Danger).Wrap()
		}
	}

	if st.Admin.ChannelsLoading && len(st.Admin.Channels) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.ChannelsErr != "" {
		ui.Text(c, st.Admin.ChannelsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Channels) == 0 {
		ui.Text(c, i18n.T("admin.notifications.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	channels := st.Admin.Channels
	list := s.adminListFor(&s.adminChannelList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(channels) {
			return channels[i].ID
		}
		return i
	}
	ui.List(c, list, len(channels), func(i int) {
		channel := channels[i]
		ui.Box(c).Key("admin-channel-"+channel.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(3).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Text(c, channel.Name).FontSize(11).Bold().SingleLine()
						ui.Badge(c, adminChannelTypeLabel(channel.ChannelType)).FontSize(9)
						ui.Badge(c, adminEnabledLabel(channel.IsEnabled)).FontSize(9)
					})
					meta := []string{}
					if !channel.CreatedAt.IsZero() {
						meta = append(meta, i18n.T("admin.notifications.created")+": "+i18n.FormatShortDateTime(channel.CreatedAt))
					}
					if config := strings.TrimSpace(channel.ConfigJSON); config != "" && config != "{}" {
						meta = append(meta, config)
					}
					if len(meta) > 0 {
						ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).
							SingleLine()
					}
				})
				ui.Row(c).Gap(6).Wrap().Children(func() {
					ui.Button(c, i18n.T("admin.notifications.test")).OnClick(func() {
						if s.Actions != nil {
							s.Actions.TestNotificationChannel(channel.ID,
								strings.TrimSpace(s.adminChannelTestTitle),
								strings.TrimSpace(s.adminChannelTestBody))
						}
					}).Label(i18n.T("admin.notifications.testLabel", channel.Name))
					ui.Button(c, i18n.T("admin.catalog.delete")).OnClick(func() {
						if s.Actions != nil {
							s.Actions.RequestDeleteChannel(channel.ID)
						}
					}).Label(i18n.T("admin.notifications.deleteLabel", channel.Name))
				})
			})
		})
	}).FillWidth().Padding(2)
}

func (s *Shell) adminChannelForm(c *ui.Context) {
	t := c.Theme()
	labels := adminChannelTypeLabels()
	if s.adminChannelType < 0 || s.adminChannelType >= len(labels) {
		s.adminChannelType = 0
	}
	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, i18n.T("admin.notifications.new")).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.notifications.type"), func() {
					label := labels[s.adminChannelType]
					ui.Select(c, &label, labels).Width(170).OnChange(func() {
						s.adminChannelType = adminLabelIndex(labels, label)
					})
				})
				ui.Field(c, i18n.T("admin.notifications.name"), func() {
					ui.TextInput(c, &s.adminChannelName).Width(220)
				})
				ui.Field(c, i18n.T("admin.notifications.deviceID"), func() {
					ui.TextInput(c, &s.adminChannelDeviceID).Width(220)
				})
			})
			ui.Field(c, i18n.T("admin.notifications.config"), func() {
				ui.TextInput(c, &s.adminChannelConfig).Placeholder(`{"url":"https://…"}`).Width(460)
			})
			ui.Text(c, i18n.T("admin.notifications.configHelp")).FontSize(9).TextColor(t.TextMuted).Wrap()
			ui.Field(c, i18n.T("admin.notifications.secret"), func() {
				ui.TextInput(c, &s.adminChannelSecret).Password().Width(300)
			})
			ui.Text(c, i18n.T("admin.notifications.secretHelp")).FontSize(9).TextColor(t.TextMuted).Wrap()
			ui.Toggle(c, &s.adminChannelEnabled, i18n.T("admin.notifications.enabled"))
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.catalog.create")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					s.Actions.CreateNotificationChannel(hubclient.CreateNotificationChannelInput{
						DeviceID:        strings.TrimSpace(s.adminChannelDeviceID),
						ChannelType:     adminChannelTypeValues()[s.adminChannelType],
						Name:            strings.TrimSpace(s.adminChannelName),
						ConfigJSON:      strings.TrimSpace(s.adminChannelConfig),
						SecretPlaintext: s.adminChannelSecret,
						IsEnabled:       s.adminChannelEnabled,
					})
					// Write-only: never keep a copy after dispatch.
					s.adminChannelSecret = ""
					s.adminChannelOpen = false
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
					s.adminChannelSecret = ""
					s.adminChannelOpen = false
				})
			})
		})
	})
}

// adminNotificationHistory renders the durable delivery attempt history.
func (s *Shell) adminNotificationHistory(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, i18n.T("admin.notifications.history.title")).FontSize(12).Bold()
			ui.Text(c, i18n.T("admin.notifications.history.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
			ui.Text(c, i18n.T("admin.notifications.history.readOnly")).FontSize(9).TextColor(t.TextMuted).Wrap()
		})
		ui.Text(c, i18n.T("admin.notifications.history.count", st.Admin.NotificationTotal)).
			FontSize(9).TextColor(t.TextMuted)
		ui.Button(c, i18n.T("admin.notifications.history.refresh")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshAdmin()
			}
		})
	})
	s.adminNotificationHistoryFilters(c, st)

	if st.Admin.NotificationsLoading && len(st.Admin.Notifications) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.NotificationsErr != "" {
		ui.Text(c, st.Admin.NotificationsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	deliveries := st.Admin.Notifications
	if len(deliveries) == 0 {
		ui.Text(c, i18n.T("admin.notifications.history.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	s.adminPager(c, "admin.notifications.history", st.Admin.NotificationOffset,
		st.Admin.NotificationTotal, adminNotificationPageSize, func(delta int) {
			if s.Actions != nil {
				s.Actions.SetAdminNotificationPage(delta)
			}
		})
	list := s.adminListFor(&s.adminNotificationList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(deliveries) {
			return deliveries[i].ID
		}
		return i
	}
	ui.List(c, list, len(deliveries), func(i int) {
		s.adminNotificationDeliveryRow(c, deliveries[i])
	}).FillWidth().Padding(2)
}

func (s *Shell) adminNotificationHistoryFilters(c *ui.Context, st app.State) {
	t := c.Theme()
	channelOptions := []string{i18n.T("admin.notifications.history.allChannels")}
	channelIDs := []string{""}
	for _, channel := range st.Admin.Channels {
		label := channel.Name
		if strings.TrimSpace(label) == "" {
			label = shortID(channel.ID)
		}
		label = label + " · " + adminChannelTypeLabel(channel.ChannelType)
		channelOptions = append(channelOptions, label)
		channelIDs = append(channelIDs, channel.ID)
	}
	selected := channelOptions[0]
	for i, id := range channelIDs {
		if id == st.Admin.NotificationChannelID {
			selected = channelOptions[i]
		}
	}
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.notifications.history.channel"), func() {
			ui.Select(c, &selected, channelOptions).Width(260).OnChange(func() {
				idx := adminLabelIndex(channelOptions, selected)
				if s.Actions == nil || idx < 0 || idx >= len(channelIDs) {
					return
				}
				s.Actions.SetAdminNotificationFilter(channelIDs[idx], st.Admin.NotificationStatus,
					st.Admin.NotificationFrom, st.Admin.NotificationTo)
			})
		})
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("admin.notifications.history.status")).FontSize(9).TextColor(t.TextMuted)
			statuses := adminDeliveryStatusValues()
			labels := adminDeliveryStatusLabels()
			idx := adminDeliveryStatusIndex(st.Admin.NotificationStatus)
			ui.Segmented(c, &idx, labels...).OnChange(func() {
				if s.Actions == nil || idx < 0 || idx >= len(statuses) {
					return
				}
				s.Actions.SetAdminNotificationFilter(st.Admin.NotificationChannelID, statuses[idx],
					st.Admin.NotificationFrom, st.Admin.NotificationTo)
			})
		})
		ui.Field(c, i18n.T("admin.notifications.history.from"), func() {
			ui.TextInput(c, &s.adminNotificationFrom).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Field(c, i18n.T("admin.notifications.history.to"), func() {
			ui.TextInput(c, &s.adminNotificationTo).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Button(c, i18n.T("admin.notifications.history.apply")).OnClick(func() {
			if s.Actions == nil {
				return
			}
			s.Actions.SetAdminNotificationFilter(st.Admin.NotificationChannelID, st.Admin.NotificationStatus,
				strings.TrimSpace(s.adminNotificationFrom), strings.TrimSpace(s.adminNotificationTo))
		})
		ui.Button(c, i18n.T("admin.notifications.history.reset")).OnClick(func() {
			s.adminNotificationFrom = ""
			s.adminNotificationTo = ""
			if s.Actions != nil {
				s.Actions.ResetAdminNotificationFilters()
			}
		})
	})
}

func (s *Shell) adminNotificationDeliveryRow(c *ui.Context, delivery hubclient.NotificationDelivery) {
	t := c.Theme()
	channelLabel := strings.TrimSpace(delivery.ChannelName)
	if channelLabel == "" {
		channelLabel = shortID(delivery.ChannelID)
	}
	if channelLabel == "" {
		channelLabel = i18n.T("admin.notifications.history.deletedChannel")
	}
	ui.Box(c).Key("admin-delivery-"+delivery.ID).FillWidth().Padding(8, 10).Radius(8).
		Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(3).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Badge(c, adminChannelTypeLabel(delivery.ChannelType)).FontSize(9)
				ui.Text(c, channelLabel).FontSize(11).Bold().SingleLine()
				ui.Badge(c, adminDeliveryStatusLabel(delivery.Status)).FontSize(9)
				ui.Text(c, delivery.EventType).FontSize(9).TextColor(t.TextMuted).SingleLine()
			})
			meta := []string{
				i18n.T("admin.notifications.history.attempt", delivery.Attempt),
				i18n.T("admin.notifications.history.duration", delivery.DurationMS),
			}
			if delivery.HTTPStatus > 0 {
				meta = append(meta, i18n.T("admin.notifications.history.http", delivery.HTTPStatus))
			}
			if delivery.RecipientHint != "" {
				meta = append(meta, i18n.T("admin.notifications.history.recipient", delivery.RecipientHint))
			}
			if !delivery.CreatedAt.IsZero() {
				meta = append(meta, i18n.T("admin.notifications.history.created",
					i18n.FormatShortDateTime(delivery.CreatedAt)))
			}
			if !delivery.FinishedAt.IsZero() {
				meta = append(meta, i18n.T("admin.notifications.history.finished",
					i18n.FormatShortDateTime(delivery.FinishedAt)))
			}
			ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
			if delivery.ErrorCode != "" || delivery.ErrorRedacted != "" {
				code := delivery.ErrorCode
				if code == "" {
					code = i18n.T("admin.notifications.history.error")
				}
				ui.Text(c, i18n.T("admin.notifications.history.errorLine", code, delivery.ErrorRedacted)).
					FontSize(9).TextColor(t.Danger).Wrap()
			}
			if len(delivery.ApprovalID) > 0 {
				ui.Text(c, i18n.T("admin.notifications.history.approval", shortID(delivery.ApprovalID))).
					FontSize(9).TextColor(t.TextMuted)
			}
		})
	})
}

func adminDeliveryStatusValues() []string {
	return []string{
		hubclient.DeliveryStatusAll,
		hubclient.DeliveryStatusDelivered,
		hubclient.DeliveryStatusFailed,
		hubclient.DeliveryStatusDeadLetter,
		hubclient.DeliveryStatusPending,
		hubclient.DeliveryStatusSending,
	}
}

func adminDeliveryStatusLabels() []string {
	return []string{
		i18n.T("admin.notifications.history.status.all"),
		i18n.T("admin.notifications.history.status.delivered"),
		i18n.T("admin.notifications.history.status.failed"),
		i18n.T("admin.notifications.history.status.deadLetter"),
		i18n.T("admin.notifications.history.status.pending"),
		i18n.T("admin.notifications.history.status.sending"),
	}
}

func adminDeliveryStatusIndex(status string) int {
	normalized := strings.ToLower(strings.TrimSpace(status))
	if normalized == "" {
		normalized = hubclient.DeliveryStatusAll
	}
	for i, value := range adminDeliveryStatusValues() {
		if value == normalized {
			return i
		}
	}
	return 0
}

func adminDeliveryStatusLabel(status string) string {
	values := adminDeliveryStatusValues()
	labels := adminDeliveryStatusLabels()
	normalized := strings.ToLower(strings.TrimSpace(status))
	for i, value := range values {
		if value == normalized {
			return labels[i]
		}
	}
	return status
}

func adminChannelTypeValues() []string {
	return []string{"webhook", "ntfy", "bark", "telegram", "slack", "feishu", "wecom", "email"}
}

func adminChannelTypeLabels() []string {
	return []string{
		i18n.T("admin.notifications.type.webhook"),
		i18n.T("admin.notifications.type.ntfy"),
		i18n.T("admin.notifications.type.bark"),
		i18n.T("admin.notifications.type.telegram"),
		i18n.T("admin.notifications.type.slack"),
		i18n.T("admin.notifications.type.feishu"),
		i18n.T("admin.notifications.type.wecom"),
		i18n.T("admin.notifications.type.email"),
	}
}

func adminChannelTypeLabel(channelType string) string {
	values := adminChannelTypeValues()
	labels := adminChannelTypeLabels()
	for i, value := range values {
		if value == strings.ToLower(strings.TrimSpace(channelType)) {
			return labels[i]
		}
	}
	return channelType
}
