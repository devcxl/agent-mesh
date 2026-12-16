package views

import (
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

var adminSections = []app.AdminSection{
	app.AdminSectionWorkspaces,
	app.AdminSectionMembers,
	app.AdminSectionDevices,
	app.AdminSectionAgents,
	app.AdminSectionModels,
	app.AdminSectionSecrets,
	app.AdminSectionNotifications,
	app.AdminSectionUsage,
	app.AdminSectionMemory,
	app.AdminSectionA2A,
	app.AdminSectionAudit,
}

func adminSectionLabel(section app.AdminSection) string {
	switch section {
	case app.AdminSectionMembers:
		return i18n.T("admin.tab.members")
	case app.AdminSectionDevices:
		return i18n.T("admin.tab.devices")
	case app.AdminSectionAgents:
		return i18n.T("admin.tab.agents")
	case app.AdminSectionModels:
		return i18n.T("admin.tab.models")
	case app.AdminSectionSecrets:
		return i18n.T("admin.tab.secrets")
	case app.AdminSectionNotifications:
		return i18n.T("admin.tab.notifications")
	case app.AdminSectionUsage:
		return i18n.T("admin.tab.usage")
	case app.AdminSectionMemory:
		return i18n.T("admin.tab.memory")
	case app.AdminSectionA2A:
		return i18n.T("admin.tab.a2a")
	case app.AdminSectionAudit:
		return i18n.T("admin.tab.audit")
	default:
		return i18n.T("admin.tab.workspaces")
	}
}

func adminSectionIndex(section app.AdminSection) int {
	for i, candidate := range adminSections {
		if candidate == section {
			return i
		}
	}
	return 0
}

// adminView is the Phase A administration console: workspaces, members,
// devices/enrollment and a read-only agent inventory. Non-admins see a
// permission state; the Hub still enforces every mutation.
func (s *Shell) adminView(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(1100).Gap(12).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Column(c).Gap(2).Grow(1).Children(func() {
					ui.Text(c, i18n.T("admin.title")).FontSize(14).Bold()
					ui.Text(c, i18n.T("admin.subtitle")).FontSize(10).TextColor(t.TextMuted).Wrap()
				})
				ui.Button(c, i18n.T("common.refresh")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RefreshAdmin()
					}
				})
			})

			if st.Admin.Err != "" {
				ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).
					Border(1, t.Danger).Children(func() {
					ui.Text(c, st.Admin.Err).FontSize(10).TextColor(t.Danger).Wrap()
				})
			}
			if st.Admin.Notice != "" {
				ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).
					Border(1, t.Border).Children(func() {
					ui.Text(c, st.Admin.Notice).FontSize(10).TextColor(t.Success).Wrap()
				})
			}

			if !st.AdminAllowed() {
				s.adminPermissionState(c)
				s.adminConfirmDialog(c, st)
				return
			}

			idx := adminSectionIndex(st.Admin.Section)
			labels := make([]string, 0, len(adminSections))
			for _, section := range adminSections {
				labels = append(labels, adminSectionLabel(section))
			}
			ui.Tabs(c, &idx, labels...).OnChange(func() {
				if s.Actions != nil {
					s.Actions.SelectAdminSection(adminSections[idx])
				}
			})

			switch adminSections[idx] {
			case app.AdminSectionMembers:
				s.adminMembers(c, st)
			case app.AdminSectionDevices:
				s.adminDevices(c, st)
			case app.AdminSectionAgents:
				s.adminAgents(c, st)
			case app.AdminSectionModels:
				s.adminModels(c, st)
			case app.AdminSectionSecrets:
				s.adminSecrets(c, st)
			case app.AdminSectionNotifications:
				s.adminNotifications(c, st)
			case app.AdminSectionUsage:
				s.adminUsage(c, st)
			case app.AdminSectionMemory:
				s.adminMemory(c, st)
			case app.AdminSectionA2A:
				s.adminA2A(c, st)
			case app.AdminSectionAudit:
				s.adminAudit(c, st)
			default:
				s.adminWorkspaces(c, st)
			}
			s.adminConfirmDialog(c, st)
			s.adminTokenDialog(c, st)
		})
	})
}

func (s *Shell) adminPermissionState(c *ui.Context) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(16, 18).Radius(12).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, i18n.T("admin.permission.title")).FontSize(12).Bold()
			ui.Text(c, i18n.T("admin.permission.body")).FontSize(10).TextColor(t.TextMuted).Wrap()
			ui.Text(c, i18n.T("admin.permission.hint")).FontSize(10).TextColor(t.TextMuted).Wrap()
		})
	})
}

func (s *Shell) adminWorkspaces(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, i18n.T("admin.workspaces.title")).FontSize(12).Bold().Grow(1)
		if !s.adminCreateOpen {
			ui.Button(c, i18n.T("admin.workspaces.new")).OnClick(func() {
				s.adminCreateOpen = true
				s.adminEditOpen = false
			})
		}
	})

	if s.adminCreateOpen {
		s.adminCreateForm(c)
	}

	if s.adminEditOpen {
		s.adminEditForm(c, st)
	}

	if st.Admin.WorkspacesLoading && len(st.Admin.Workspaces) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.WorkspacesErr != "" {
		ui.Text(c, st.Admin.WorkspacesErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Workspaces) == 0 {
		ui.Text(c, i18n.T("admin.workspaces.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	workspaces := st.Admin.Workspaces
	list := s.adminListFor(&s.adminWorkspaceList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(workspaces) {
			return workspaces[i].ID
		}
		return i
	}
	ui.List(c, list, len(workspaces), func(i int) {
		s.adminWorkspaceRow(c, st, workspaces[i])
	}).Grow(1).FillWidth().Padding(2)
}

func (s *Shell) adminListFor(slot **ui.ListState) *ui.ListState {
	if *slot == nil {
		*slot = &ui.ListState{}
	}
	return *slot
}

func (s *Shell) adminCreateForm(c *ui.Context) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, i18n.T("admin.workspaces.new")).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.workspaces.name"), func() {
					ui.TextInput(c, &s.adminCreateName).Placeholder(i18n.T("admin.workspaces.namePlaceholder")).Width(240)
				})
				ui.Field(c, i18n.T("admin.workspaces.budget"), func() {
					ui.TextInput(c, &s.adminCreateBudget).Placeholder(i18n.T("admin.workspaces.budgetPlaceholder")).Width(150)
				})
				ui.Field(c, i18n.T("admin.workspaces.concurrency"), func() {
					ui.TextInput(c, &s.adminCreateConcurrency).Placeholder("10").Width(100)
				})
			})
			ui.Field(c, i18n.T("admin.workspaces.description"), func() {
				ui.TextInput(c, &s.adminCreateDescription).Width(420)
			})
			ui.Column(c).Gap(4).Children(func() {
				ui.Text(c, i18n.T("admin.workspaces.mode")).FontSize(10).TextColor(t.TextMuted)
				idx := s.adminCreateMode
				ui.Segmented(c, &idx, i18n.T("admin.mode.personal"), i18n.T("admin.mode.team")).Width(220).
					OnChange(func() { s.adminCreateMode = idx })
			})
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.workspaces.create")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					s.Actions.CreateWorkspace(hubclient.CreateWorkspaceInput{
						Name:                  strings.TrimSpace(s.adminCreateName),
						Description:           strings.TrimSpace(s.adminCreateDescription),
						Mode:                  adminModeValue(s.adminCreateMode),
						MonthlyBudgetUSD:      strings.TrimSpace(s.adminCreateBudget),
						MaxConcurrentSessions: parsePositiveInt(s.adminCreateConcurrency),
					})
					s.adminCreateOpen = false
					s.adminCreateName = ""
					s.adminCreateDescription = ""
					s.adminCreateBudget = ""
					s.adminCreateConcurrency = ""
					s.adminCreateMode = 0
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.adminCreateOpen = false })
			})
		})
	})
}

func (s *Shell) adminEditForm(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, i18n.T("admin.workspaces.edit")).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.workspaces.name"), func() {
					ui.TextInput(c, &s.adminEditName).Width(240)
				})
				ui.Field(c, i18n.T("admin.workspaces.budget"), func() {
					ui.TextInput(c, &s.adminEditBudget).Width(150)
				})
				ui.Field(c, i18n.T("admin.workspaces.concurrency"), func() {
					ui.TextInput(c, &s.adminEditConcurrency).Width(100)
				})
			})
			ui.Field(c, i18n.T("admin.workspaces.description"), func() {
				ui.TextInput(c, &s.adminEditDescription).Width(420)
			})
			ui.Column(c).Gap(4).Children(func() {
				ui.Text(c, i18n.T("admin.workspaces.mode")).FontSize(10).TextColor(t.TextMuted)
				idx := s.adminEditMode
				ui.Segmented(c, &idx, i18n.T("admin.mode.personal"), i18n.T("admin.mode.team")).Width(220).
					OnChange(func() { s.adminEditMode = idx })
			})
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.workspaces.save")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					id := s.adminEditID
					if id == "" {
						id = st.CurrentWorkspace
					}
					s.Actions.UpdateWorkspace(hubclient.UpdateWorkspaceInput{
						WorkspaceID:           id,
						Name:                  strings.TrimSpace(s.adminEditName),
						Description:           strings.TrimSpace(s.adminEditDescription),
						Mode:                  adminModeValue(s.adminEditMode),
						MonthlyBudgetUSD:      strings.TrimSpace(s.adminEditBudget),
						MaxConcurrentSessions: parsePositiveInt(s.adminEditConcurrency),
					})
					s.adminEditOpen = false
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.adminEditOpen = false })
			})
		})
	})
}

func (s *Shell) adminWorkspaceRow(c *ui.Context, st app.State, ws app.AdminWorkspace) {
	t := c.Theme()
	current := ws.ID == st.CurrentWorkspace
	row := ui.Box(c).Key("admin-ws-"+ws.ID).FillWidth().Padding(10, 12).Radius(10).
		Background(t.Surface).Border(1, t.Border)
	if current {
		row.Border(2, t.Accent)
	}
	row.Children(func() {
		ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Gap(3).Grow(1).Children(func() {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, ws.Name).FontSize(12).Bold().SingleLine()
					if current {
						ui.Badge(c, i18n.T("admin.workspaces.current")).FontSize(9)
					}
					ui.Badge(c, adminStatusLabel(ws.Status)).FontSize(9)
				})
				if ws.Description != "" {
					ui.Text(c, ws.Description).FontSize(10).TextColor(t.TextMuted).Wrap()
				}
				meta := []string{
					i18n.T("admin.workspaces.roleValue", membershipRoleLabel(ws.Role)),
					i18n.T("admin.workspaces.modeValue", adminModeLabel(ws.Mode)),
					adminBudgetLabel(ws),
					i18n.T("admin.workspaces.concurrencyValue", ws.MaxConcurrentSessions),
				}
				ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
			})
			ui.Row(c).Gap(6).Wrap().Children(func() {
				if !current {
					ui.Button(c, i18n.T("admin.workspaces.switch")).OnClick(func() {
						if s.Actions != nil {
							s.Actions.SwitchAdminWorkspace(ws.ID)
						}
					}).Label(i18n.T("admin.workspaces.switchLabel", ws.Name))
				}
				ui.Button(c, i18n.T("admin.workspaces.edit")).OnClick(func() {
					s.adminEditOpen = true
					s.adminCreateOpen = false
					s.adminEditID = ws.ID
					s.adminEditName = ws.Name
					s.adminEditDescription = ws.Description
					s.adminEditMode = adminModeIndex(ws.Mode)
					s.adminEditBudget = strings.TrimSpace(ws.MonthlyBudgetUSD)
					s.adminEditConcurrency = ""
					if ws.MaxConcurrentSessions > 0 {
						s.adminEditConcurrency = strconv.Itoa(int(ws.MaxConcurrentSessions))
					}
				}).Label(i18n.T("admin.workspaces.editLabel", ws.Name))
				archived := strings.EqualFold(ws.Status, "archived")
				label := i18n.T("admin.workspaces.archive")
				labelAccessible := i18n.T("admin.workspaces.archiveLabel", ws.Name)
				if archived {
					label = i18n.T("admin.workspaces.unarchive")
					labelAccessible = i18n.T("admin.workspaces.unarchiveLabel", ws.Name)
				}
				ui.Button(c, label).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RequestArchiveWorkspace(ws.ID, !archived)
					}
				}).Label(labelAccessible)
			})
		})
	})
}

func (s *Shell) adminMembers(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, i18n.T("admin.members.title")).FontSize(12).Bold().Grow(1)
		ui.TextInput(c, &s.adminMemberSearch).Placeholder(i18n.T("admin.members.search")).
			Label(i18n.T("admin.members.search")).Width(220)
		ui.Button(c, i18n.T("admin.members.searchAction")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.AdminMemberSearch(s.adminMemberSearch)
			}
		})
	})

	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.TextInput(c, &s.adminAddMember).Placeholder(i18n.T("admin.members.addPlaceholder")).
			Label(i18n.T("admin.members.addPlaceholder")).Width(260)
		role := membershipRoleLabel(adminRoleValue(s.adminAddRole))
		ui.Select(c, &role, adminRoleLabels()).Width(140).OnChange(func() {
			s.adminAddRole = adminRoleIndexForLabel(role)
		})
		ui.Button(c, i18n.T("admin.members.add")).OnClick(func() {
			if s.Actions == nil {
				return
			}
			s.Actions.AddMember(s.adminAddMember, role)
			s.adminAddMember = ""
		})
	})

	if st.Admin.MembersLoading && len(st.Admin.Members) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.MembersErr != "" {
		ui.Text(c, st.Admin.MembersErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Members) == 0 {
		ui.Text(c, i18n.T("admin.members.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	members := st.Admin.Members
	list := s.adminListFor(&s.adminMemberList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(members) {
			return members[i].UserID
		}
		return i
	}
	ui.List(c, list, len(members), func(i int) {
		member := members[i]
		row := ui.Box(c).Key("admin-member-"+member.UserID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border)
		row.Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(2).Grow(1).Children(func() {
					name := member.DisplayName
					if name == "" {
						name = member.Email
					}
					if name == "" {
						name = member.UserID
					}
					ui.Text(c, name).FontSize(11).Bold().SingleLine()
					ui.Text(c, member.Email+" · "+shortID(member.UserID)).FontSize(9).TextColor(t.TextMuted).SingleLine()
				})
				role := membershipRoleLabel(s.adminMemberRoleValue(member.UserID, member.Role))
				ui.Select(c, &role, adminRoleLabels()).Width(130).OnChange(func() {
					if s.adminMemberRole == nil {
						s.adminMemberRole = map[string]string{}
					}
					s.adminMemberRole[member.UserID] = role
					if s.Actions != nil {
						s.Actions.AddMember(member.UserID, role)
					}
				})
				ui.Button(c, i18n.T("admin.members.remove")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RequestRemoveMember(member.UserID)
					}
				}).Label(i18n.T("admin.members.removeLabel", adminMemberName(member)))
			})
		})
	}).Grow(1).FillWidth().Padding(2)
}

func (s *Shell) adminDevices(c *ui.Context, st app.State) {
	t := c.Theme()
	statuses := []string{"", "online", "offline", "busy", "revoked"}
	statusLabels := []string{
		i18n.T("admin.devices.all"),
		i18n.T("admin.devices.online"),
		i18n.T("admin.devices.offline"),
		i18n.T("admin.devices.busy"),
		i18n.T("admin.devices.revoked"),
	}
	ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, i18n.T("admin.devices.title")).FontSize(12).Bold().Grow(1)
		idx := s.adminDeviceFilter
		ui.Segmented(c, &idx, statusLabels...).Width(420).OnChange(func() {
			s.adminDeviceFilter = idx
			if s.Actions != nil {
				s.Actions.AdminDeviceFilter(statuses[idx], s.adminIncludeRevoked)
			}
		})
		include := s.adminIncludeRevoked
		ui.Toggle(c, &include, i18n.T("admin.devices.includeRevoked")).OnChange(func() {
			s.adminIncludeRevoked = include
			if s.Actions != nil {
				status := ""
				if s.adminDeviceFilter >= 0 && s.adminDeviceFilter < len(statuses) {
					status = statuses[s.adminDeviceFilter]
				}
				s.Actions.AdminDeviceFilter(status, include)
			}
		})
	})

	s.adminEnrollmentForm(c)

	if st.Admin.DevicesLoading && len(st.Admin.Devices) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.DevicesErr != "" {
		ui.Text(c, st.Admin.DevicesErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Devices) == 0 {
		ui.Text(c, i18n.T("admin.devices.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	now := time.Now()
	devices := st.Admin.Devices
	list := s.adminListFor(&s.adminDeviceList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(devices) {
			return devices[i].ID
		}
		return i
	}
	ui.List(c, list, len(devices), func(i int) {
		s.adminDeviceRow(c, st, devices[i], now)
	}).Grow(1).FillWidth().Padding(2)
}

func (s *Shell) adminEnrollmentForm(c *ui.Context) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(10, 12).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, i18n.T("admin.enrollment.title")).FontSize(11).Bold()
			ui.Text(c, i18n.T("admin.enrollment.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
			ui.Row(c).Gap(10).AlignItems(ui.End).Wrap().Children(func() {
				roleLabels := adminTokenRoleLabels()
				role := roleLabels[s.adminTokenRole]
				ui.Field(c, i18n.T("admin.enrollment.role"), func() {
					ui.Select(c, &role, roleLabels).Width(170).OnChange(func() {
						s.adminTokenRole = adminTokenRoleIndexForLabel(role)
					})
				})
				ui.Field(c, i18n.T("admin.enrollment.ttl"), func() {
					ui.TextInput(c, &s.adminTokenTTL).Placeholder("3600").Width(110)
				})
				ui.Field(c, i18n.T("admin.enrollment.note"), func() {
					ui.TextInput(c, &s.adminTokenNote).Width(260)
				})
				ui.Button(c, i18n.T("admin.enrollment.create")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					ttl := parsePositiveInt(s.adminTokenTTL)
					s.Actions.CreateEnrollmentToken(hubclient.EnrollmentTokenInput{
						ACLRole:      adminTokenRoleValues()[s.adminTokenRole],
						WorkspaceIDs: []string{s.appWorkspaceID()},
						Note:         strings.TrimSpace(s.adminTokenNote),
						TTLSeconds:   int32(ttl),
					})
					s.adminTokenNote = ""
					s.adminTokenTTL = ""
				})
			})
		})
	})
}

// appWorkspaceID is the workspace the console currently targets. It is read
// from the shell state so the token is scoped exactly like the other RPCs.
func (s *Shell) appWorkspaceID() string {
	return s.state().CurrentWorkspace
}

func (s *Shell) adminDeviceRow(c *ui.Context, st app.State, device hubclient.Device, now time.Time) {
	t := c.Theme()
	row := ui.Box(c).Key("admin-device-"+device.ID).FillWidth().Padding(10, 12).Radius(10).
		Background(t.Surface).Border(1, t.Border)
	row.Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, device.Name).FontSize(12).Bold().SingleLine()
				ui.Badge(c, adminDeviceStatusLabel(device.Status)).FontSize(9)
				ui.Text(c, device.DeviceType+" · "+device.ACLRole).FontSize(9).TextColor(t.TextMuted)
				ui.Text(c, device.WGIP).FontSize(9).TextColor(t.TextMuted)
				ui.Text(c, i18n.T("admin.devices.protocol", device.ProtocolVersion)).FontSize(9).TextColor(t.TextMuted)
				if !device.LastSeenAt.IsZero() {
					ui.Text(c, i18n.T("admin.devices.lastSeen", i18n.FormatRelative(device.LastSeenAt, now))).
						FontSize(9).TextColor(t.TextMuted)
				}
			})
			if len(device.Grants) > 0 {
				ui.Row(c).Gap(6).Wrap().Children(func() {
					for _, grant := range device.Grants {
						grant := grant
						label := i18n.T("admin.devices.grantValue", st.WorkspaceName(grant.WorkspaceID), adminAccessLabel(grant.AccessMode))
						if grant.WorkspaceID == st.CurrentWorkspace {
							ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
								ui.Badge(c, label).FontSize(9)
								ui.Button(c, i18n.T("admin.devices.removeAccess")).OnClick(func() {
									if s.Actions != nil {
										s.Actions.RemoveDeviceGrant(device.ID)
									}
								}).Label(i18n.T("admin.devices.removeAccessLabel", device.Name))
							})
						} else {
							ui.Badge(c, label).FontSize(9)
						}
					}
				})
			}
			if len(device.Endpoints) > 0 {
				parts := make([]string, 0, len(device.Endpoints))
				for _, endpoint := range device.Endpoints {
					parts = append(parts, i18n.T("admin.devices.endpoint",
						endpoint.ServiceType, endpoint.Protocol, endpoint.Port, endpoint.HealthStatus))
				}
				ui.Text(c, strings.Join(parts, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
			}
			ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				mode := adminAccessLabel(s.adminGrantModeValue(device.ID))
				ui.Select(c, &mode, adminAccessLabels()).Width(140).OnChange(func() {
					if s.adminGrantMode == nil {
						s.adminGrantMode = map[string]int{}
					}
					s.adminGrantMode[device.ID] = adminAccessModeIndex(mode)
				})
				ui.Button(c, i18n.T("admin.devices.grant")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.GrantDevice(device.ID, s.adminGrantModeValue(device.ID))
					}
				}).Label(i18n.T("admin.devices.grantLabel", device.Name))
				ui.Button(c, i18n.T("admin.devices.revoke")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RequestRevokeDevice(device.ID)
					}
				}).Label(i18n.T("admin.devices.revokeLabel", device.Name))
			})
		})
	})
}

func (s *Shell) adminAgents(c *ui.Context, st app.State) {
	t := c.Theme()
	canManage := st.AdminWorkspaceAdmin() || st.SystemAdmin()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, i18n.T("admin.agents.title")).FontSize(12).Bold()
			ui.Text(c, i18n.T("admin.agents.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		})
		if canManage && !s.adminAgentOpen {
			ui.Button(c, i18n.T("admin.agents.new")).OnClick(func() {
				s.openAgentForm(hubclient.AgentDetail{}, st)
			})
		}
	})
	if !canManage {
		ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).
			Border(1, t.Border).Children(func() {
			ui.Text(c, i18n.T("admin.agents.readonly")).FontSize(10).TextColor(t.TextMuted).Wrap()
		})
	}
	if s.adminAgentOpen && canManage {
		s.adminAgentForm(c, st)
	}
	if st.Admin.AgentsLoading && len(st.Admin.Agents) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.AgentsErr != "" {
		ui.Text(c, st.Admin.AgentsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Agents) == 0 {
		ui.Text(c, i18n.T("admin.agents.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	agents := st.Admin.Agents
	list := s.adminListFor(&s.adminAgentList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(agents) {
			return agents[i].ID
		}
		return i
	}
	ui.List(c, list, len(agents), func(i int) {
		agent := agents[i]
		ui.Box(c).Key("admin-agent-"+agent.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(3).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Text(c, agent.Name).FontSize(11).Bold().SingleLine()
						if agent.WorkspaceID == "" {
							ui.Badge(c, i18n.T("admin.agents.global")).FontSize(9)
						}
						if agent.RoleType != "" {
							ui.Badge(c, agentRoleLabel(agent.RoleType)).FontSize(9)
						}
						if agent.IsDefault {
							ui.Badge(c, i18n.T("admin.agents.defaultYes")).FontSize(9)
						}
					})
					model := agent.ModelDisplayName
					if model == "" {
						model = agent.ModelID
					}
					meta := []string{i18n.T("admin.agents.model") + ": " + model}
					if agent.DefaultBudgetUSD != "" {
						meta = append(meta, i18n.T("admin.agents.budget")+": "+agent.DefaultBudgetUSD)
					}
					if len(agent.ToolKeys) > 0 {
						meta = append(meta, i18n.T("admin.agents.tools")+": "+strings.Join(agent.ToolKeys, ", "))
					}
					ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
					if agent.SystemPrompt != "" {
						ui.Text(c, agent.SystemPrompt).FontSize(9).TextColor(t.TextMuted).SingleLine()
					}
				})
				if canManage && agent.WorkspaceID != "" {
					ui.Row(c).Gap(6).Wrap().Children(func() {
						ui.Button(c, i18n.T("admin.catalog.edit")).OnClick(func() {
							s.adminAgentOpen = true
							s.adminAgentEditID = agent.ID
							s.adminAgentLoadedID = ""
							if s.Actions != nil {
								s.Actions.LoadAgent(agent.ID)
							}
						}).Label(i18n.T("admin.agents.editLabel", agent.Name))
						ui.Button(c, i18n.T("admin.catalog.delete")).OnClick(func() {
							if s.Actions != nil {
								s.Actions.RequestDeleteAgent(agent.ID)
							}
						}).Label(i18n.T("admin.agents.deleteLabel", agent.Name))
					})
				}
			})
		})
	}).FillWidth().Padding(2)
}

func (s *Shell) adminConfirmDialog(c *ui.Context, st app.State) {
	if st.Admin.Confirm == nil || s.Actions == nil {
		return
	}
	confirm := st.Admin.Confirm
	title := i18n.T("admin.confirm.title")
	message := i18n.T("admin.confirm.message")
	action := i18n.T("admin.confirm.action")
	destructive := true
	var wsName, memberName, deviceName string
	var providerName, modelName, secretName, channelName string
	var memoryName, agentName string
	switch confirm.Kind {
	case app.AdminConfirmArchive:
		wsName = st.WorkspaceName(confirm.WorkspaceID)
		title = i18n.T("admin.confirm.archive.title", wsName)
		message = i18n.T("admin.confirm.archive.message")
		action = i18n.T("admin.workspaces.archive")
	case app.AdminConfirmUnarchive:
		wsName = st.WorkspaceName(confirm.WorkspaceID)
		title = i18n.T("admin.confirm.unarchive.title", wsName)
		message = i18n.T("admin.confirm.unarchive.message")
		action = i18n.T("admin.workspaces.unarchive")
		destructive = false
	case app.AdminConfirmRemove:
		memberName = confirm.UserID
		for _, member := range st.Admin.Members {
			if member.UserID == confirm.UserID {
				memberName = adminMemberName(member)
			}
		}
		title = i18n.T("admin.confirm.removeMember.title", memberName)
		message = i18n.T("admin.confirm.removeMember.message")
		action = i18n.T("admin.members.remove")
	case app.AdminConfirmRevoke:
		deviceName = shortID(confirm.DeviceID)
		for _, device := range st.Admin.Devices {
			if device.ID == confirm.DeviceID && device.Name != "" {
				deviceName = device.Name
			}
		}
		title = i18n.T("admin.confirm.revoke.title", deviceName)
		message = i18n.T("admin.confirm.revoke.message")
		action = i18n.T("admin.devices.revoke")
	case app.AdminConfirmDeleteProvider:
		providerName = shortID(confirm.ProviderID)
		for _, provider := range st.Admin.Providers {
			if provider.ID == confirm.ProviderID && provider.Name != "" {
				providerName = provider.Name
			}
		}
		title = i18n.T("admin.confirm.deleteProvider.title", providerName)
		message = i18n.T("admin.confirm.deleteProvider.message")
		action = i18n.T("admin.confirm.delete.action")
	case app.AdminConfirmDeleteModel:
		modelName = shortID(confirm.ModelID)
		for _, model := range st.Admin.Models {
			if model.ID == confirm.ModelID {
				if model.DisplayName != "" {
					modelName = model.DisplayName
				} else if model.ModelCode != "" {
					modelName = model.ModelCode
				}
			}
		}
		title = i18n.T("admin.confirm.deleteModel.title", modelName)
		message = i18n.T("admin.confirm.deleteModel.message")
		action = i18n.T("admin.confirm.delete.action")
	case app.AdminConfirmDeleteSecret:
		secretName = shortID(confirm.SecretID)
		for _, secret := range st.Admin.Secrets {
			if secret.ID == confirm.SecretID && secret.Name != "" {
				secretName = secret.Name
			}
		}
		title = i18n.T("admin.confirm.deleteSecret.title", secretName)
		message = i18n.T("admin.confirm.deleteSecret.message")
		if dependents, channels := st.AdminSecretDependents(confirm.SecretID); dependents+channels > 0 {
			message += " " + i18n.T("admin.confirm.deleteSecret.dependents", dependents, channels)
		}
		action = i18n.T("admin.confirm.delete.action")
	case app.AdminConfirmDeleteChannel:
		channelName = shortID(confirm.ChannelID)
		for _, channel := range st.Admin.Channels {
			if channel.ID == confirm.ChannelID && channel.Name != "" {
				channelName = channel.Name
			}
		}
		title = i18n.T("admin.confirm.deleteChannel.title", channelName)
		message = i18n.T("admin.confirm.deleteChannel.message")
		action = i18n.T("admin.confirm.delete.action")
	case app.AdminConfirmDeleteAgent:
		agentName = shortID(confirm.AgentID)
		for _, agent := range st.Admin.Agents {
			if agent.ID == confirm.AgentID && agent.Name != "" {
				agentName = agent.Name
			}
		}
		title = i18n.T("admin.confirm.deleteAgent.title", agentName)
		message = i18n.T("admin.confirm.deleteAgent.message")
		action = i18n.T("admin.confirm.delete.action")
	case app.AdminConfirmDeleteMemory:
		memoryName = shortID(confirm.MemoryID)
		for _, memory := range st.Admin.Memories {
			if memory.ID == confirm.MemoryID {
				memoryName = adminMemoryTitle(memory)
				break
			}
		}
		title = i18n.T("admin.confirm.deleteMemory.title", memoryName)
		message = i18n.T("admin.confirm.deleteMemory.message")
		action = i18n.T("admin.memory.delete")
	case app.AdminConfirmReembed:
		limit := confirm.ReembedLimit
		if limit != 50 && limit != 100 {
			limit = 50
		}
		title = i18n.T("admin.confirm.reembed.title")
		message = i18n.T("admin.confirm.reembed.message", limit)
		action = i18n.T("admin.memory.reembed.confirmAction")
		destructive = false
	}
	open := true
	choice := ui.AlertDialogWith(c, &open, title, message,
		ui.AlertButton{Label: i18n.T("common.cancel")},
		ui.AlertButton{Label: action, Destructive: destructive},
	)
	if !open {
		if choice == 1 {
			s.Actions.ConfirmAdmin()
		} else {
			s.Actions.CancelAdmin()
		}
	}
}

func (s *Shell) adminTokenDialog(c *ui.Context, st app.State) {
	token := st.Admin.EnrollmentToken
	if token == nil {
		return
	}
	t := c.Theme()
	open := true
	ui.Modal(c, &open, func() {
		panel := ui.Box(c).Width(620).Padding(18, 20).Radius(12).Background(t.Background).
			Border(1, t.Border)
		panel.Children(func() {
			ui.Column(c).Gap(10).Children(func() {
				ui.Text(c, i18n.T("admin.token.title")).FontSize(13).Bold()
				ui.Text(c, i18n.T("admin.token.warning")).FontSize(10).TextColor(t.Warning).Wrap()
				ui.Text(c, i18n.T("admin.token.label")).FontSize(9).TextColor(t.TextMuted)
				ui.Text(c, token.Plaintext).FontSize(12).Bold().Wrap()
				ui.Text(c, i18n.T("admin.token.commandLabel")).FontSize(9).TextColor(t.TextMuted)
				ui.Text(c, token.JoinCommand).FontSize(10).Wrap()
				ui.Row(c).Gap(8).Wrap().Children(func() {
					ui.Button(c, i18n.T("admin.token.copyToken")).OnClick(func() {
						c.WriteClipboard(token.Plaintext)
						c.Toast(i18n.T("admin.token.copied"))
					})
					ui.Button(c, i18n.T("admin.token.copyCommand")).OnClick(func() {
						c.WriteClipboard(token.JoinCommand)
						c.Toast(i18n.T("admin.token.copied"))
					})
					ui.Button(c, i18n.T("admin.token.done")).OnClick(func() {
						open = false
						if s.Actions != nil {
							s.Actions.CloseEnrollmentToken()
						}
					})
				})
			})
		})
	})
	if !open && s.Actions != nil {
		s.Actions.CloseEnrollmentToken()
	}
}

func adminModeValue(idx int) string {
	if idx == 1 {
		return "team"
	}
	return "personal"
}

func adminModeIndex(mode string) int {
	if strings.EqualFold(strings.TrimSpace(mode), "team") {
		return 1
	}
	return 0
}

func adminModeLabel(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), "team") {
		return i18n.T("admin.mode.team")
	}
	return i18n.T("admin.mode.personal")
}

func adminStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active":
		return i18n.T("admin.status.active")
	case "archived":
		return i18n.T("admin.status.archived")
	case "deleted":
		return i18n.T("admin.status.deleted")
	case "":
		return i18n.T("common.unknown")
	default:
		return status
	}
}

func adminDeviceStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "online":
		return i18n.T("admin.devices.online")
	case "offline":
		return i18n.T("admin.devices.offline")
	case "busy":
		return i18n.T("admin.devices.busy")
	case "revoked":
		return i18n.T("admin.devices.revoked")
	default:
		return i18n.T("common.unknown")
	}
}

func adminAccessLabel(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), "read_only") ||
		strings.EqualFold(strings.TrimSpace(mode), "read-only") {
		return i18n.T("admin.devices.mode.readOnly")
	}
	return i18n.T("admin.devices.mode.execute")
}

func adminBudgetLabel(ws app.AdminWorkspace) string {
	budget := strings.TrimSpace(ws.MonthlyBudgetUSD)
	if budget == "" {
		return i18n.T("admin.workspaces.budgetUnlimited")
	}
	spent := strings.TrimSpace(ws.BudgetPeriodSpentUSD)
	if spent == "" {
		return i18n.T("admin.workspaces.budgetValue", budget)
	}
	return i18n.T("admin.workspaces.budgetSpent", spent, budget)
}

func adminRoleValue(idx int) string {
	switch idx {
	case 0:
		return "owner"
	case 1:
		return "admin"
	case 3:
		return "viewer"
	default:
		return "member"
	}
}

func adminRoleLabels() []string {
	return []string{
		i18n.T("role.owner"),
		i18n.T("role.admin"),
		i18n.T("role.member"),
		i18n.T("role.viewer"),
	}
}

func adminRoleIndexForLabel(label string) int {
	for i, candidate := range adminRoleLabels() {
		if candidate == label {
			return i
		}
	}
	return 2
}

func adminTokenRoleValues() []string {
	return []string{"worker_node", "owner_device", "mobile_client", "readonly_client"}
}

func adminTokenRoleLabels() []string {
	return []string{
		i18n.T("admin.enrollment.role.worker"),
		i18n.T("admin.enrollment.role.owner"),
		i18n.T("admin.enrollment.role.mobile"),
		i18n.T("admin.enrollment.role.readonly"),
	}
}

func adminTokenRoleIndexForLabel(label string) int {
	for i, candidate := range adminTokenRoleLabels() {
		if candidate == label {
			return i
		}
	}
	return 0
}

func adminAccessLabels() []string {
	return []string{
		i18n.T("admin.devices.mode.execute"),
		i18n.T("admin.devices.mode.readOnly"),
	}
}

func adminAccessModeIndex(label string) int {
	if label == i18n.T("admin.devices.mode.readOnly") {
		return 1
	}
	return 0
}

func adminMemberName(member hubclient.WorkspaceMember) string {
	if member.DisplayName != "" {
		return member.DisplayName
	}
	if member.Email != "" {
		return member.Email
	}
	return member.UserID
}

func (s *Shell) adminMemberRoleValue(userID, fallback string) string {
	if s.adminMemberRole != nil {
		if role, ok := s.adminMemberRole[userID]; ok {
			return role
		}
	}
	if fallback == "" {
		fallback = "member"
	}
	return fallback
}

func (s *Shell) adminGrantModeValue(deviceID string) string {
	if s.adminGrantMode != nil && s.adminGrantMode[deviceID] == 1 {
		return "read_only"
	}
	return "execute"
}

func parsePositiveInt(raw string) int32 {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0
	}
	return int32(n)
}
