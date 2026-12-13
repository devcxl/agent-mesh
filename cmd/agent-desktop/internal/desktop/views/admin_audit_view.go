package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminAudit renders the Phase B3 read-only task/approval feed. Rows come from
// the Hub's audit projection: task payloads are redacted and bounded, and
// approval rows never carry arguments or decision notes. Payload text is
// rendered with ui.Text, so it can never be interpreted as markup.
func (s *Shell) adminAudit(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Gap(2).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("admin.audit.title")).FontSize(12).Bold().Grow(1)
			ui.Text(c, i18n.T("admin.audit.count", st.Admin.AuditTotal)).FontSize(9).TextColor(t.TextMuted)
			ui.Button(c, i18n.T("admin.audit.refresh")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshAdmin()
				}
			})
		})
		ui.Text(c, i18n.T("admin.audit.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		ui.Text(c, i18n.T("admin.audit.readOnly")).FontSize(9).TextColor(t.TextMuted).Wrap()
	})
	s.adminAuditFilters(c, st)
	s.adminAuditEvents(c, st)
}

func (s *Shell) adminAuditFilters(c *ui.Context, st app.State) {
	sources := hubclient.AuditSourceValues()
	sourceLabels := make([]string, 0, len(sources))
	for _, source := range sources {
		sourceLabels = append(sourceLabels, adminAuditSourceLabel(source))
	}
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("admin.audit.source")).FontSize(9).TextColor(c.Theme().TextMuted)
			idx := adminAuditSourceIndex(st.Admin.AuditSource)
			ui.Segmented(c, &idx, sourceLabels...).OnChange(func() {
				if s.Actions == nil || idx < 0 || idx >= len(sources) {
					return
				}
				s.Actions.SetAdminAuditFilter(sources[idx], st.Admin.AuditEventType,
					st.Admin.AuditActorUserID, st.Admin.AuditActorDeviceID,
					st.Admin.AuditFrom, st.Admin.AuditTo)
			})
		})
		ui.Field(c, i18n.T("admin.audit.eventType"), func() {
			ui.TextInput(c, &s.adminAuditEventType).Placeholder(i18n.T("admin.audit.eventTypePlaceholder")).Width(220)
		})
		ui.Field(c, i18n.T("admin.audit.knownEventTypes"), func() {
			options := adminAuditEventTypeOptions()
			selected := s.adminAuditEventType
			if !containsString(options, selected) {
				selected = options[0]
			}
			ui.Select(c, &selected, options).Width(220).OnChange(func() {
				if selected == options[0] {
					s.adminAuditEventType = ""
					return
				}
				s.adminAuditEventType = selected
			})
		})
		ui.Field(c, i18n.T("admin.audit.actorUser"), func() {
			ui.TextInput(c, &s.adminAuditActorUser).Placeholder("uuid").Width(250)
		})
		ui.Field(c, i18n.T("admin.audit.actorDevice"), func() {
			ui.TextInput(c, &s.adminAuditActorDevice).Placeholder("uuid").Width(250)
		})
	})
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.audit.from"), func() {
			ui.TextInput(c, &s.adminAuditFrom).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Field(c, i18n.T("admin.audit.to"), func() {
			ui.TextInput(c, &s.adminAuditTo).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Button(c, i18n.T("admin.audit.apply")).OnClick(func() {
			if s.Actions == nil {
				return
			}
			s.Actions.SetAdminAuditFilter(st.Admin.AuditSource,
				strings.TrimSpace(s.adminAuditEventType),
				strings.TrimSpace(s.adminAuditActorUser),
				strings.TrimSpace(s.adminAuditActorDevice),
				strings.TrimSpace(s.adminAuditFrom),
				strings.TrimSpace(s.adminAuditTo))
		})
		ui.Button(c, i18n.T("admin.audit.reset")).OnClick(func() {
			s.adminAuditEventType = ""
			s.adminAuditActorUser = ""
			s.adminAuditActorDevice = ""
			s.adminAuditFrom = ""
			s.adminAuditTo = ""
			if s.Actions != nil {
				s.Actions.ResetAdminAuditFilters()
			}
		})
	})
}

func (s *Shell) adminAuditEvents(c *ui.Context, st app.State) {
	t := c.Theme()
	if st.Admin.AuditLoading && len(st.Admin.AuditEvents) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.AuditErr != "" {
		ui.Text(c, st.Admin.AuditErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	events := st.Admin.AuditEvents
	if len(events) == 0 {
		ui.Text(c, i18n.T("admin.audit.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	// The pager sits above the feed so a long, image-free log keeps its
	// controls visible without scrolling the whole section.
	s.adminPager(c, "admin.audit", st.Admin.AuditOffset, st.Admin.AuditTotal, adminAuditPageSize,
		func(delta int) {
			if s.Actions != nil {
				s.Actions.SetAdminAuditPage(delta)
			}
		})
	list := s.adminListFor(&s.adminAuditList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(events) {
			return events[i].Source + "-" + events[i].ID
		}
		return i
	}
	ui.List(c, list, len(events), func(i int) {
		s.adminAuditRow(c, events[i])
	}).Grow(1).FillWidth().Padding(2)
}

func (s *Shell) adminAuditRow(c *ui.Context, event hubclient.AuditEvent) {
	t := c.Theme()
	ui.Box(c).Key("admin-audit-"+event.Source+"-"+event.ID).FillWidth().Padding(8, 10).Radius(8).
		Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(3).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Badge(c, adminAuditSourceLabel(event.Source)).FontSize(9)
				ui.Text(c, event.EventType).FontSize(10).Bold().SingleLine()
				ui.Text(c, i18n.FormatShortDateTime(event.CreatedAt)).FontSize(9).TextColor(t.TextMuted)
			})
			if event.Summary != "" {
				ui.Text(c, event.Summary).FontSize(10).Wrap()
			}
			if event.PayloadJSON != "" {
				open := s.adminAuditPayloadState(event.ID)
				label := i18n.T("admin.audit.payloadShow", shortID(event.ID))
				if *open {
					label = i18n.T("admin.audit.payloadHide", shortID(event.ID))
				}
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Button(c, label).OnClick(func() { *open = !*open })
				})
				if *open {
					ui.Text(c, event.PayloadJSON).FontSize(9).TextColor(t.TextMuted).Wrap()
				}
			}
			ui.Text(c, adminAuditActorLine(event)).FontSize(9).TextColor(t.TextMuted).Wrap()
			if ids := adminAuditIDs(event); ids != "" {
				ui.Text(c, ids).FontSize(9).TextColor(t.TextMuted).Wrap()
			}
		})
	})
}

// adminAuditPayloadState keeps one stable open flag per event so a click
// survives the next frame and does not reopen other rows.
func (s *Shell) adminAuditPayloadState(id string) *bool {
	if s.adminAuditPayloadOpen == nil {
		s.adminAuditPayloadOpen = map[string]*bool{}
	}
	if open := s.adminAuditPayloadOpen[id]; open != nil {
		return open
	}
	open := new(bool)
	s.adminAuditPayloadOpen[id] = open
	return open
}

func adminAuditSourceIndex(source string) int {
	normalized := strings.ToLower(strings.TrimSpace(source))
	for i, candidate := range hubclient.AuditSourceValues() {
		if candidate == normalized {
			return i
		}
	}
	return 0
}

func adminAuditSourceLabel(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case hubclient.AuditSourceAll:
		return i18n.T("admin.audit.source.all")
	case hubclient.AuditSourceTask:
		return i18n.T("admin.audit.source.task")
	case hubclient.AuditSourceApproval:
		return i18n.T("admin.audit.source.approval")
	case hubclient.AuditSourceNotification:
		return i18n.T("admin.audit.source.notification")
	case hubclient.AuditSourceWorkspace:
		return i18n.T("admin.audit.source.workspace")
	case hubclient.AuditSourceMember:
		return i18n.T("admin.audit.source.member")
	case hubclient.AuditSourceDevice:
		return i18n.T("admin.audit.source.device")
	case hubclient.AuditSourceCatalog:
		return i18n.T("admin.audit.source.catalog")
	case hubclient.AuditSourceSecret:
		return i18n.T("admin.audit.source.secret")
	case hubclient.AuditSourceMemory:
		return i18n.T("admin.audit.source.memory")
	default:
		return i18n.T("admin.audit.source.unknown")
	}
}

func adminAuditActorLine(event hubclient.AuditEvent) string {
	parts := make([]string, 0, 4)
	actorType := strings.ToLower(strings.TrimSpace(event.ActorType))
	if actorType != "" {
		parts = append(parts, adminAuditActorTypeLabel(actorType))
	}
	if event.ActorUserID != "" {
		parts = append(parts, i18n.T("admin.audit.actorUserValue", shortID(event.ActorUserID)))
	}
	if event.ActorDeviceID != "" {
		parts = append(parts, i18n.T("admin.audit.actorDeviceValue", shortID(event.ActorDeviceID)))
	}
	if event.ActorAgentID != "" {
		parts = append(parts, i18n.T("admin.audit.actorAgentValue", shortID(event.ActorAgentID)))
	}
	if len(parts) == 0 {
		return i18n.T("admin.audit.actorUnknown")
	}
	return i18n.T("admin.audit.actor", strings.Join(parts, " · "))
}

func adminAuditActorTypeLabel(actorType string) string {
	switch actorType {
	case "user":
		return i18n.T("admin.audit.actorType.user")
	case "agent":
		return i18n.T("admin.audit.actorType.agent")
	case "system":
		return i18n.T("admin.audit.actorType.system")
	default:
		return actorType
	}
}

func adminAuditIDs(event hubclient.AuditEvent) string {
	ids := make([]string, 0, 4)
	if event.TaskID != "" {
		ids = append(ids, i18n.T("admin.audit.taskId", shortID(event.TaskID)))
	}
	if event.SessionID != "" {
		ids = append(ids, i18n.T("admin.audit.sessionId", shortID(event.SessionID)))
	}
	if event.ApprovalID != "" {
		ids = append(ids, i18n.T("admin.audit.approvalId", shortID(event.ApprovalID)))
	}
	if event.ResourceID != "" {
		label := strings.TrimSpace(event.ResourceType)
		if label == "" {
			label = i18n.T("admin.audit.resource")
		}
		ids = append(ids, i18n.T("admin.audit.resourceId", label, shortID(event.ResourceID)))
	}
	return strings.Join(ids, " · ")
}

func adminAuditEventTypeOptions() []string {
	options := make([]string, 0, 1+len(hubclient.AuditTaskEventTypes)+len(hubclient.AuditApprovalEventTypes)+len(hubclient.AuditDurableEventTypes))
	options = append(options, i18n.T("admin.audit.knownEventTypes.all"))
	options = append(options, hubclient.AuditApprovalEventTypes...)
	options = append(options, hubclient.AuditDurableEventTypes...)
	options = append(options, hubclient.AuditTaskEventTypes...)
	return options
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
