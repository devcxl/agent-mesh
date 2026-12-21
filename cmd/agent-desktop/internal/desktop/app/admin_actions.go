package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// clearAdminSecret drops the one-time enrollment material. Call it on logout,
// workspace switch and whenever a section refresh must not keep a stale token.
func clearAdminSecret(admin *AdminState) {
	if admin == nil {
		return
	}
	admin.EnrollmentToken = nil
}

// updateAdmin applies fn only while workspaceID/epoch are still current. It is
// the stale-response guard for every admin read and mutation.
func (a *App) updateAdmin(workspaceID string, epoch uint64, fn func(*State)) bool {
	a.mu.Lock()
	if a.adminEpoch != epoch || a.state.CurrentWorkspace != workspaceID {
		a.mu.Unlock()
		return false
	}
	fn(&a.state)
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	return true
}

// adminContext snapshots the admin API, active workspace and epoch, and
// rejects mutations for non-admins before any RPC is sent. The Hub still
// enforces the real check.
func (a *App) adminContext() (AdminAPI, string, uint64, bool) {
	a.mu.Lock()
	api := a.admin
	workspaceID := a.state.CurrentWorkspace
	epoch := a.adminEpoch
	allowed := a.state.AdminAllowed()
	a.mu.Unlock()
	switch {
	case api == nil:
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.service") })
		return nil, workspaceID, epoch, false
	case workspaceID == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.workspace") })
		return nil, workspaceID, epoch, false
	case !allowed:
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.permission.denied") })
		return nil, workspaceID, epoch, false
	}
	return api, workspaceID, epoch, true
}

// RefreshAdmin reloads the workspace list plus the current section, and always
// reloads agents so the Agents section is ready when selected. Every response
// is dropped if the workspace or admin epoch moved meanwhile.
func (a *App) RefreshAdmin() {
	a.mu.Lock()
	api := a.admin
	workspaceID := a.state.CurrentWorkspace
	allowed := a.state.AdminAllowed()
	systemAdmin := a.state.SystemAdmin()
	search := a.state.Admin.MemberSearch
	deviceStatus := a.state.Admin.DeviceStatus
	includeRevoked := a.state.Admin.IncludeRevoked
	a.adminEpoch++
	epoch := a.adminEpoch
	a.mu.Unlock()

	if api == nil {
		a.update(func(s *State) {
			s.Admin.Enabled = false
			s.Admin.AuditLoading = false
			s.Admin.Err = i18n.T("admin.error.service")
		})
		return
	}
	if workspaceID == "" {
		a.update(func(s *State) {
			s.Admin.Enabled = false
			s.Admin.AuditLoading = false
			s.Admin.Err = i18n.T("admin.error.workspace")
		})
		return
	}
	if !allowed {
		a.update(func(s *State) {
			s.Admin.Enabled = false
			s.Admin.Err = i18n.T("admin.permission.denied")
			s.Admin.Workspaces = nil
			s.Admin.Members = nil
			s.Admin.Devices = nil
			s.Admin.Agents = nil
			s.Admin.BuiltinTools = nil
			s.Admin.BuiltinToolsLoading = false
			s.Admin.BuiltinToolsErr = ""
			s.Admin.AgentDetail = nil
			s.Admin.AgentDetailLoading = false
			s.Admin.AgentDetailErr = ""
			s.Admin.Providers = nil
			s.Admin.Models = nil
			s.Admin.Secrets = nil
			s.Admin.Channels = nil
			s.Admin.NotificationTest = nil
			s.Admin.Notifications = nil
			s.Admin.NotificationTotal = 0
			s.Admin.NotificationsLoading = false
			s.Admin.UsageSnapshots = nil
			s.Admin.UsageSnapshotTotal = 0
			s.Admin.UsageSnapshotsLoading = false
			s.Admin.AuditEvents = nil
			s.Admin.AuditTotal = 0
			s.Admin.AuditLoading = false
			clearAdminSecret(&s.Admin)
		})
		return
	}
	a.update(func(s *State) {
		s.Admin.Enabled = true
		s.Admin.Err = ""
		s.Admin.WorkspacesLoading = true
		s.Admin.MembersLoading = true
		s.Admin.DevicesLoading = true
		s.Admin.AgentsLoading = true
		s.Admin.BuiltinToolsLoading = true
		s.Admin.AgentDetail = nil
		s.Admin.AgentDetailLoading = false
		s.Admin.AgentDetailErr = ""
		s.Admin.ProvidersLoading = true
		s.Admin.ModelsLoading = true
		s.Admin.SecretsLoading = true
		s.Admin.ChannelsLoading = true
		s.Admin.NotificationsLoading = true
		s.Admin.UsageSummaryLoading = true
		s.Admin.UsageRecordsLoading = true
		s.Admin.UsageSnapshotsLoading = true
		s.Admin.MemoryLoading = true
		s.Admin.DelegationsLoading = true
		s.Admin.AuditLoading = true
		s.Admin.WorkspacesErr = ""
		s.Admin.MembersErr = ""
		s.Admin.DevicesErr = ""
		s.Admin.AgentsErr = ""
		s.Admin.BuiltinToolsErr = ""
		s.Admin.ProvidersErr = ""
		s.Admin.ModelsErr = ""
		s.Admin.SecretsErr = ""
		s.Admin.ChannelsErr = ""
		s.Admin.NotificationsErr = ""
		s.Admin.UsageSummaryErr = ""
		s.Admin.UsageRecordsErr = ""
		s.Admin.UsageSnapshotsErr = ""
		s.Admin.MemoryErr = ""
		s.Admin.DelegationsErr = ""
		s.Admin.AuditErr = ""
	})

	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()

		list, err := api.ListAdminWorkspaces(ctx)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.WorkspacesLoading = false
				s.Admin.WorkspacesErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				roles := map[string]string{}
				for _, m := range s.Account.Memberships {
					roles[m.WorkspaceID] = m.Role
				}
				rows := make([]AdminWorkspace, 0, len(list))
				for _, ws := range list {
					role := roles[ws.ID]
					// A freshly created workspace is not in the cached GetMe
					// memberships yet; its owner is this user by construction.
					if role == "" && ws.OwnerUserID != "" && ws.OwnerUserID == s.Account.ID {
						role = "owner"
					}
					rows = append(rows, AdminWorkspace{
						ID:                    ws.ID,
						Name:                  ws.Name,
						Description:           ws.Description,
						Status:                ws.Status,
						Mode:                  ws.Mode,
						MonthlyBudgetUSD:      ws.MonthlyBudgetUSD,
						BudgetPeriodSpentUSD:  ws.BudgetPeriodSpentUSD,
						MaxConcurrentSessions: ws.MaxConcurrentSessions,
						OwnerUserID:           ws.OwnerUserID,
						Role:                  role,
					})
				}
				s.Admin.Workspaces = rows
				s.Admin.WorkspacesLoading = false
				s.Admin.WorkspacesErr = ""
				s.Admin.LoadedAt = a.now()
			})
		}

		// Members and agents are cheap; load them even when the section is
		// Workspaces or Devices so a section switch is instant.
		members, membersErr := api.ListWorkspaceMembers(ctx, workspaceID, search, 200, 0)
		if membersErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.MembersLoading = false
				s.Admin.MembersErr = i18n.T("admin.error.load", hubclient.DescribeError(membersErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Members = members.Members
				s.Admin.MembersLoading = false
				s.Admin.MembersErr = ""
			})
		}

		devices, devicesErr := api.ListDevices(ctx, hubclient.ListDevicesInput{
			WorkspaceID:    workspaceID,
			IncludeRevoked: includeRevoked,
			Status:         deviceStatus,
			Limit:          200,
		})
		if devicesErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.DevicesLoading = false
				s.Admin.DevicesErr = i18n.T("admin.error.load", hubclient.DescribeError(devicesErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Devices = devices.Devices
				s.Admin.DevicesLoading = false
				s.Admin.DevicesErr = ""
			})
		}

		agents, agentsErr := api.ListAgents(ctx, hubclient.ListAgentsInput{
			WorkspaceID:   workspaceID,
			IncludeGlobal: true,
			Limit:         200,
		})
		if agentsErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.AgentsLoading = false
				s.Admin.AgentsErr = i18n.T("admin.error.load", hubclient.DescribeError(agentsErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Agents = agents.Agents
				s.Admin.AgentsLoading = false
				s.Admin.AgentsErr = ""
			})
		}

		tools, toolsErr := api.ListBuiltinCatalog(ctx, workspaceID)
		if toolsErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.BuiltinToolsLoading = false
				s.Admin.BuiltinToolsErr = i18n.T("admin.error.load", hubclient.DescribeError(toolsErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.BuiltinTools = tools
				s.Admin.BuiltinToolsLoading = false
				s.Admin.BuiltinToolsErr = ""
			})
		}

		providers, providersErr := api.ListModelProviders(ctx, workspaceID, false)
		if providersErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.ProvidersLoading = false
				s.Admin.ProvidersErr = i18n.T("admin.error.load", hubclient.DescribeError(providersErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Providers = providers
				s.Admin.ProvidersLoading = false
				s.Admin.ProvidersErr = ""
			})
		}

		models, modelsErr := api.ListModels(ctx, workspaceID, "", false)
		if modelsErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.ModelsLoading = false
				s.Admin.ModelsErr = i18n.T("admin.error.load", hubclient.DescribeError(modelsErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Models = models
				s.Admin.ModelsLoading = false
				s.Admin.ModelsErr = ""
			})
		}

		secrets, secretsErr := api.ListSecretsMetadata(ctx, workspaceID)
		if secretsErr == nil && systemAdmin {
			// Global secrets are listed under a system-only RPC. A workspace
			// admin can still see the workspace scope.
			global, globalErr := api.ListSecretsMetadata(ctx, "")
			if globalErr == nil {
				secrets = append(global, secrets...)
			} else {
				secretsErr = globalErr
			}
		}
		if secretsErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.SecretsLoading = false
				s.Admin.SecretsErr = i18n.T("admin.error.load", hubclient.DescribeError(secretsErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Secrets = secrets
				s.Admin.SecretsLoading = false
				s.Admin.SecretsErr = ""
			})
		}

		channels, channelsErr := api.ListNotificationChannels(ctx, workspaceID)
		if channelsErr != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.ChannelsLoading = false
				s.Admin.ChannelsErr = i18n.T("admin.error.load", hubclient.DescribeError(channelsErr))
			})
		} else {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Channels = channels
				s.Admin.ChannelsLoading = false
				s.Admin.ChannelsErr = ""
			})
		}

		a.refreshAdminSections(ctx, api, workspaceID, epoch, systemAdmin)
	}()
}

// SelectAdminSection switches the admin section and refreshes its data.
func (a *App) SelectAdminSection(section AdminSection) {
	switch section {
	case AdminSectionWorkspaces, AdminSectionMembers, AdminSectionDevices, AdminSectionAgents,
		AdminSectionModels, AdminSectionSecrets, AdminSectionNotifications,
		AdminSectionUsage, AdminSectionMemory, AdminSectionA2A, AdminSectionAudit:
	default:
		return
	}
	a.update(func(s *State) { s.Admin.Section = section })
	a.RefreshAdmin()
}

// SetAdminMemberSearch applies a roster search and reloads.
func (a *App) SetAdminMemberSearch(query string) {
	a.update(func(s *State) { s.Admin.MemberSearch = strings.TrimSpace(query) })
	a.RefreshAdmin()
}

// SetAdminDeviceFilter applies status/revoked filters and reloads.
func (a *App) SetAdminDeviceFilter(status string, includeRevoked bool) {
	a.update(func(s *State) {
		s.Admin.DeviceStatus = strings.ToLower(strings.TrimSpace(status))
		if s.Admin.DeviceStatus == "all" {
			s.Admin.DeviceStatus = ""
		}
		s.Admin.IncludeRevoked = includeRevoked
	})
	a.RefreshAdmin()
}

// RefreshAgents reloads the agent list and tool catalog.
func (a *App) RefreshAgents() { a.RefreshAdmin() }

// CreateWorkspace creates a workspace and reloads the switcher.
func (a *App) CreateWorkspace(in hubclient.CreateWorkspaceInput) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.nameRequired") })
		return
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		created, err := api.CreateWorkspace(ctx, in)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.createWorkspace", hubclient.DescribeError(err))
			})
			return
		}
		a.reloadWorkspaceSwitcher(ctx, created)
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.workspaceCreated", created.Name)
		})
		a.RefreshAdmin()
	}()
}

// UpdateWorkspace edits the current workspace's editable fields.
func (a *App) UpdateWorkspace(in hubclient.UpdateWorkspaceInput) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if strings.TrimSpace(in.WorkspaceID) == "" {
		in.WorkspaceID = workspaceID
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.nameRequired") })
		return
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		updated, err := api.UpdateWorkspace(ctx, in)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.updateWorkspace", hubclient.DescribeError(err))
			})
			return
		}
		a.reloadWorkspaceSwitcher(ctx, updated)
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.workspaceUpdated", updated.Name)
		})
		a.RefreshAdmin()
	}()
}

// ArchiveWorkspace archives or unarchives a workspace.
func (a *App) ArchiveWorkspace(workspaceID string, archive bool) {
	api, current, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if strings.TrimSpace(workspaceID) == "" {
		workspaceID = current
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		updated, err := api.ArchiveWorkspace(ctx, workspaceID, archive, key)
		if err != nil {
			a.updateAdmin(current, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.archiveWorkspace", hubclient.DescribeError(err))
			})
			return
		}
		keyName := "admin.notice.workspaceArchived"
		if !archive {
			keyName = "admin.notice.workspaceUnarchived"
		}
		if updated.ID != current {
			// A non-active workspace moved in or out of the switcher's
			// active-only view; the active one stays put.
			a.reloadWorkspaceSwitcher(ctx, updated)
		}
		a.updateAdmin(current, epoch, func(s *State) {
			for i := range s.Workspaces {
				if s.Workspaces[i].ID == updated.ID {
					s.Workspaces[i].Name = updated.Name
					s.Workspaces[i].Status = updated.Status
				}
			}
			s.Admin.Notice = i18n.T(keyName, updated.Name)
		})
		a.RefreshAdmin()
	}()
}

// AddMember upserts a workspace member by e-mail or user id.
func (a *App) AddMember(emailOrID, role string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	target := strings.TrimSpace(emailOrID)
	if target == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.memberRequired") })
		return
	}
	var userID, email string
	if strings.Contains(target, "@") {
		email = target
	} else {
		userID = target
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		member, err := api.AddWorkspaceMember(ctx, workspaceID, userID, email, role, key)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminMemberError("admin.error.addMember", err)
			})
			return
		}
		name := member.DisplayName
		if name == "" {
			name = member.Email
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.memberAdded", name)
		})
		a.RefreshAdmin()
	}()
}

// RemoveMember removes a member. The caller confirms first in the UI.
func (a *App) RemoveMember(userID string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if strings.TrimSpace(userID) == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.memberRequired") })
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		removed, err := api.RemoveWorkspaceMember(ctx, workspaceID, userID, "", key)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminMemberError("admin.error.removeMember", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			if removed {
				s.Admin.Notice = i18n.T("admin.notice.memberRemoved")
			}
		})
		a.RefreshAdmin()
	}()
}

// GrantDevice gives a device execute or read-only access to the current
// workspace.
func (a *App) GrantDevice(deviceID, accessMode string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if strings.TrimSpace(deviceID) == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.deviceRequired") })
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.GrantDeviceWorkspace(ctx, workspaceID, deviceID, accessMode, key); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.grantDevice", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.deviceGranted")
		})
		a.RefreshAdmin()
	}()
}

// RemoveDeviceGrant revokes a device's access to the current workspace.
func (a *App) RemoveDeviceGrant(deviceID string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if strings.TrimSpace(deviceID) == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.deviceRequired") })
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		removed, err := api.RemoveDeviceWorkspace(ctx, workspaceID, deviceID, key)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.removeDeviceGrant", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			if removed {
				s.Admin.Notice = i18n.T("admin.notice.deviceGrantRemoved")
			}
		})
		a.RefreshAdmin()
	}()
}

// RevokeDevice revokes a device globally. The caller confirms first in the UI.
func (a *App) RevokeDevice(deviceID string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if strings.TrimSpace(deviceID) == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.deviceRequired") })
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.RevokeDevice(ctx, deviceID, "", key); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.revokeDevice", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.deviceRevoked")
		})
		a.RefreshAdmin()
	}()
}

// CreateEnrollmentToken mints a one-time token. The plaintext result is stored
// only until CloseEnrollmentToken; it is never logged.
func (a *App) CreateEnrollmentToken(in hubclient.EnrollmentTokenInput) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if len(in.WorkspaceIDs) == 0 {
		in.WorkspaceIDs = []string{workspaceID}
	}
	if strings.TrimSpace(in.ACLRole) == "" {
		in.ACLRole = "worker_node"
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		token, err := api.CreateEnrollmentToken(ctx, in)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = i18n.T("admin.error.createToken", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.EnrollmentToken = &AdminEnrollmentToken{
				TokenID:      token.TokenID,
				Plaintext:    token.Plaintext,
				JoinCommand:  token.JoinCommand,
				ACLRole:      token.ACLRole,
				WorkspaceIDs: append([]string(nil), token.WorkspaceIDs...),
				TargetUserID: token.TargetUserID,
				ExpiresAt:    token.ExpiresAt,
			}
		})
	}()
}

// CloseEnrollmentToken drops the plaintext token for good.
func (a *App) CloseEnrollmentToken() {
	a.update(func(s *State) { s.Admin.EnrollmentToken = nil })
}

// RequestArchiveWorkspace opens the archive/unarchive confirmation.
func (a *App) RequestArchiveWorkspace(workspaceID string, archive bool) {
	kind := AdminConfirmArchive
	if !archive {
		kind = AdminConfirmUnarchive
	}
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: kind, WorkspaceID: workspaceID}
	})
}

// RequestRemoveMember opens the member removal confirmation.
func (a *App) RequestRemoveMember(userID string) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmRemove, UserID: userID}
	})
}

// RequestRevokeDevice opens the device revocation confirmation.
func (a *App) RequestRevokeDevice(deviceID string) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmRevoke, DeviceID: deviceID}
	})
}

// ConfirmAdmin runs the pending destructive action.
func (a *App) ConfirmAdmin() {
	a.mu.Lock()
	confirm := a.state.Admin.Confirm
	a.state.Admin.Confirm = nil
	a.mu.Unlock()
	a.publish()
	if confirm == nil {
		return
	}
	switch confirm.Kind {
	case AdminConfirmArchive:
		a.ArchiveWorkspace(confirm.WorkspaceID, true)
	case AdminConfirmUnarchive:
		a.ArchiveWorkspace(confirm.WorkspaceID, false)
	case AdminConfirmRemove:
		a.RemoveMember(confirm.UserID)
	case AdminConfirmRevoke:
		a.RevokeDevice(confirm.DeviceID)
	case AdminConfirmDeleteProvider:
		a.DeleteModelProvider(confirm.ProviderID)
	case AdminConfirmDeleteModel:
		a.DeleteModel(confirm.ModelID)
	case AdminConfirmDeleteSecret:
		a.DeleteSecret(confirm.SecretID, confirm.SecretGlobal)
	case AdminConfirmDeleteChannel:
		a.DeleteNotificationChannel(confirm.ChannelID)
	case AdminConfirmDeleteMemory:
		a.DeleteMemory(confirm.MemoryID, confirm.MemoryGlobal)
	case AdminConfirmDeleteAgent:
		a.DeleteAgent(confirm.AgentID)
	case AdminConfirmReembed:
		a.ReembedMemories(confirm.ReembedLimit)
	}
}

// CancelAdmin closes the pending confirmation without acting.
func (a *App) CancelAdmin() {
	a.update(func(s *State) { s.Admin.Confirm = nil })
}

// SwitchAdminWorkspace selects another workspace and reloads the console.
func (a *App) SwitchAdminWorkspace(workspaceID string) {
	if strings.TrimSpace(workspaceID) == "" {
		return
	}
	a.SelectWorkspaceAsync(workspaceID)
}

// reloadWorkspaceSwitcher refreshes the rail's workspace list after a create or
// update. It prefers the plain ListWorkspaces view so archived workspaces do
// not appear in the switcher, and falls back to the updated record.
func (a *App) reloadWorkspaceSwitcher(ctx context.Context, fallback hubclient.Workspace) {
	if a.auth != nil {
		if list, err := a.auth.ListWorkspaces(ctx); err == nil {
			a.setWorkspaces(list)
			return
		}
	}
	if fallback.ID == "" {
		return
	}
	a.update(func(s *State) {
		found := false
		for i := range s.Workspaces {
			if s.Workspaces[i].ID == fallback.ID {
				s.Workspaces[i].Name = fallback.Name
				found = true
			}
		}
		if !found {
			s.Workspaces = append(s.Workspaces, Workspace{
				ID:                    fallback.ID,
				Name:                  fallback.Name,
				Description:           fallback.Description,
				Status:                fallback.Status,
				Mode:                  fallback.Mode,
				MonthlyBudgetUSD:      fallback.MonthlyBudgetUSD,
				MaxConcurrentSessions: fallback.MaxConcurrentSessions,
			})
		}
	})
}

func adminMemberError(key string, err error) string {
	if errors.Is(err, hubclient.ErrLastOwner) {
		return i18n.T("admin.error.lastOwner")
	}
	if errors.Is(err, hubclient.ErrPermissionDenied) {
		return i18n.T("admin.error.forbidden")
	}
	return i18n.T(key, hubclient.DescribeError(err))
}
