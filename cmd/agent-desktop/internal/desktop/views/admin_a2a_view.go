package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminA2A renders the Phase B2 read-only A2A monitor. Delegations are never
// mutated here, and the client projection never contains ticket material.
func (s *Shell) adminA2A(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Gap(2).Children(func() {
		ui.Text(c, i18n.T("admin.a2a.title")).FontSize(12).Bold()
		ui.Text(c, i18n.T("admin.a2a.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		ui.Text(c, i18n.T("admin.a2a.readOnly")).FontSize(9).TextColor(t.TextMuted).Wrap()
	})
	s.adminA2AFilters(c, st)
	s.adminDelegations(c, st)
	s.adminDelegationDetail(c, st)
}

func (s *Shell) adminA2AFilters(c *ui.Context, st app.State) {
	statusValues := []string{
		hubclient.DelegationStatusAll,
		hubclient.DelegationStatusPending,
		hubclient.DelegationStatusDispatched,
		hubclient.DelegationStatusRunning,
		hubclient.DelegationStatusWaiting,
		hubclient.DelegationStatusCompleted,
		hubclient.DelegationStatusFailed,
		hubclient.DelegationStatusTimedOut,
		hubclient.DelegationStatusCancelled,
	}
	statusLabels := []string{
		i18n.T("admin.a2a.status.all"),
		i18n.T("admin.a2a.status.pending"),
		i18n.T("admin.a2a.status.dispatched"),
		i18n.T("admin.a2a.status.running"),
		i18n.T("admin.a2a.status.waiting"),
		i18n.T("admin.a2a.status.completed"),
		i18n.T("admin.a2a.status.failed"),
		i18n.T("admin.a2a.status.timedOut"),
		i18n.T("admin.a2a.status.cancelled"),
	}
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.a2a.status"), func() {
			label := statusLabels[adminDelegationStatusIndex(st.Admin.DelegationStatus)]
			ui.Select(c, &label, statusLabels).Width(180).OnChange(func() {
				if s.Actions != nil {
					idx := adminLabelIndex(statusLabels, label)
					s.Actions.SetAdminDelegationFilter(statusValues[idx],
						st.Admin.DelegationParent, st.Admin.DelegationTarget,
						st.Admin.DelegationFrom, st.Admin.DelegationTo)
				}
			})
		})
		ui.Field(c, i18n.T("admin.a2a.parent"), func() {
			ui.TextInput(c, &s.adminDelegationParent).Width(240)
		})
		ui.Field(c, i18n.T("admin.a2a.target"), func() {
			ui.TextInput(c, &s.adminDelegationTarget).Width(240)
		})
		ui.Field(c, i18n.T("admin.a2a.from"), func() {
			ui.TextInput(c, &s.adminDelegationFrom).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Field(c, i18n.T("admin.a2a.to"), func() {
			ui.TextInput(c, &s.adminDelegationTo).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Button(c, i18n.T("admin.a2a.apply")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SetAdminDelegationFilter(st.Admin.DelegationStatus,
					strings.TrimSpace(s.adminDelegationParent), strings.TrimSpace(s.adminDelegationTarget),
					strings.TrimSpace(s.adminDelegationFrom), strings.TrimSpace(s.adminDelegationTo))
			}
		})
	})
}

func (s *Shell) adminDelegations(c *ui.Context, st app.State) {
	t := c.Theme()
	if st.Admin.DelegationsLoading && len(st.Admin.Delegations) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.DelegationsErr != "" {
		ui.Text(c, st.Admin.DelegationsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Delegations) == 0 {
		ui.Text(c, i18n.T("admin.a2a.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	delegations := st.Admin.Delegations
	list := s.adminListFor(&s.adminDelegationList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(delegations) {
			return delegations[i].ID
		}
		return i
	}
	ui.List(c, list, len(delegations), func(i int) {
		delegation := delegations[i]
		ui.Box(c).Key("admin-delegation-"+delegation.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(3).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Badge(c, adminDelegationStatusLabel(delegation.Status)).FontSize(9)
						ui.Text(c, shortID(delegation.ID)).FontSize(10).Bold().SingleLine()
					})
					ui.Text(c, i18n.T("admin.a2a.sessions",
						shortID(delegation.ParentSessionID), shortID(delegation.ChildSessionID))).
						FontSize(9).TextColor(t.TextMuted).SingleLine()
					ui.Text(c, i18n.T("admin.a2a.source",
						shortID(delegation.SourceAgentID), shortID(delegation.TargetAgentID))).
						FontSize(9).TextColor(t.TextMuted).SingleLine()
					ui.Text(c, i18n.T("admin.a2a.devices",
						shortID(delegation.SourceDeviceID), shortID(delegation.TargetDeviceID))).
						FontSize(9).TextColor(t.TextMuted).SingleLine()
					meta := []string{
						i18n.T("admin.a2a.colBudget", adminUSD(delegation.BudgetLimitUSD)),
						i18n.T("admin.a2a.colSpent", adminUSD(delegation.SpentUSD)),
						i18n.T("admin.a2a.colReserved", adminUSD(delegation.ReservedBudgetUSD)),
						i18n.T("admin.a2a.created", i18n.FormatShortDateTime(delegation.CreatedAt)),
					}
					if !delegation.CompletedAt.IsZero() {
						meta = append(meta, i18n.T("admin.a2a.completed", i18n.FormatShortDateTime(delegation.CompletedAt)))
					}
					ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).SingleLine()
				})
				ui.Button(c, i18n.T("admin.a2a.detail")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.SelectDelegation(delegation.ID)
					}
				}).Label(i18n.T("admin.a2a.detailLabel", shortID(delegation.ID)))
			})
		})
	}).FillWidth().Padding(2)
	s.adminPager(c, "a2a", st.Admin.DelegationOffset, st.Admin.DelegationTotal, adminDelegationPageSize,
		func(delta int) {
			if s.Actions != nil {
				s.Actions.SetAdminDelegationPage(delta)
			}
		})
}

func (s *Shell) adminDelegationDetail(c *ui.Context, st app.State) {
	id := st.Admin.DelegationDetailID
	if id == "" {
		s.adminDelegationDetailID = ""
		s.adminDelegationDetailOpen = false
		return
	}
	if s.adminDelegationDetailID != id {
		s.adminDelegationDetailID = id
		s.adminDelegationDetailOpen = true
	}
	if !s.adminDelegationDetailOpen {
		// The dialog was dismissed (Escape/backdrop). Clear the selection.
		if s.Actions != nil {
			s.Actions.CloseDelegationDetail()
		}
		return
	}
	t := c.Theme()
	ui.Modal(c, &s.adminDelegationDetailOpen, func() {
		panel := ui.Box(c).Width(720).Padding(18, 20).Radius(12).Background(t.Background).
			Border(1, t.Border)
		panel.Children(func() {
			ui.Column(c).Gap(10).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					ui.Text(c, i18n.T("admin.a2a.detail")).FontSize(13).Bold().Grow(1)
					ui.Button(c, i18n.T("admin.a2a.close")).OnClick(func() {
						s.adminDelegationDetailOpen = false
					})
				})
				if st.Admin.DelegationDetailLoading {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Spinner(c)
						ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
					})
					return
				}
				if st.Admin.DelegationDetailErr != "" {
					ui.Text(c, st.Admin.DelegationDetailErr).FontSize(10).TextColor(t.Danger).Wrap()
					return
				}
				detail := st.Admin.DelegationDetail
				if detail == nil {
					return
				}
				s.adminDelegationDetailBody(c, *detail)
			})
		})
	})
}

func (s *Shell) adminDelegationDetailBody(c *ui.Context, detail hubclient.DelegationDetail) {
	t := c.Theme()
	delegation := detail.Delegation
	ui.Row(c).Gap(6).Wrap().Children(func() {
		ui.Badge(c, adminDelegationStatusLabel(delegation.Status)).FontSize(9)
		ui.Badge(c, adminCollaborationModeLabel(delegation.CollaborationMode)).FontSize(9)
		ui.Badge(c, i18n.T("admin.a2a.depth", delegation.DelegationDepth)).FontSize(9)
		ui.Badge(c, adminMergeStatusLabel(delegation.MergeStatus)).FontSize(9)
	})
	adminDetailField(c, "admin.usage.colID", delegation.ID)
	adminDetailField(c, "admin.a2a.sessionsParent", delegation.ParentSessionID)
	adminDetailField(c, "admin.a2a.sessionsChild", delegation.ChildSessionID)
	adminDetailField(c, "admin.a2a.sourceAgent", delegation.SourceAgentID)
	adminDetailField(c, "admin.a2a.targetAgent", delegation.TargetAgentID)
	adminDetailField(c, "admin.a2a.sourceDevice", delegation.SourceDeviceID)
	adminDetailField(c, "admin.a2a.targetDevice", delegation.TargetDeviceID)

	ui.Text(c, i18n.T("admin.a2a.callChain")).FontSize(10).Bold()
	if len(delegation.CallChain) == 0 {
		ui.Text(c, i18n.T("admin.a2a.callChainEmpty")).FontSize(9).TextColor(t.TextMuted)
	} else {
		ui.Text(c, strings.Join(delegation.CallChain, " → ")).FontSize(9).TextColor(t.TextMuted).Wrap()
	}

	ui.Text(c, i18n.T("admin.a2a.gitRefs")).FontSize(10).Bold()
	refs := []string{}
	if delegation.GitSyncRef != "" {
		refs = append(refs, i18n.T("admin.a2a.gitSyncRef", delegation.GitSyncRef))
	}
	if delegation.GitPatchID != "" {
		refs = append(refs, i18n.T("admin.a2a.gitPatch", delegation.GitPatchID))
	}
	if len(refs) == 0 {
		refs = append(refs, i18n.T("admin.usage.emptyValue"))
	}
	ui.Text(c, strings.Join(refs, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()

	ui.Text(c, i18n.T("admin.a2a.returnArtifact")).FontSize(10).Bold()
	if detail.ReturnArtifact == nil {
		ui.Text(c, i18n.T("admin.a2a.noReturnArtifact")).FontSize(9).TextColor(t.TextMuted)
	} else {
		artifact := detail.ReturnArtifact
		ui.Text(c, i18n.T("admin.a2a.artifactMeta", artifact.Filename, artifact.MimeType,
			i18n.FormatBytes(artifact.SizeBytes), artifact.SHA256)).FontSize(9).TextColor(t.TextMuted).Wrap()
	}

	ui.Text(c, i18n.T("admin.a2a.timeline")).FontSize(10).Bold()
	if len(detail.Timeline) == 0 {
		ui.Text(c, i18n.T("admin.usage.emptyValue")).FontSize(9).TextColor(t.TextMuted)
	} else {
		for _, entry := range detail.Timeline {
			ui.Text(c, fmt.Sprintf("%s · %s", adminTimelineEventLabel(entry.Event),
				i18n.FormatShortDateTime(entry.At))).FontSize(9).TextColor(t.TextMuted)
		}
	}
}

func adminDetailField(c *ui.Context, labelKey, value string) {
	t := c.Theme()
	if strings.TrimSpace(value) == "" {
		return
	}
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, i18n.T(labelKey)).FontSize(9).TextColor(t.TextMuted).Width(120)
		ui.Text(c, value).FontSize(10).SingleLine().Grow(1)
	})
}

func adminDelegationStatusIndex(status string) int {
	values := []string{
		hubclient.DelegationStatusAll, hubclient.DelegationStatusPending,
		hubclient.DelegationStatusDispatched, hubclient.DelegationStatusRunning,
		hubclient.DelegationStatusWaiting, hubclient.DelegationStatusCompleted,
		hubclient.DelegationStatusFailed, hubclient.DelegationStatusTimedOut,
		hubclient.DelegationStatusCancelled,
	}
	for i, value := range values {
		if value == strings.ToLower(strings.TrimSpace(status)) {
			return i
		}
	}
	return 0
}

func adminDelegationStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case hubclient.DelegationStatusPending:
		return i18n.T("admin.a2a.status.pending")
	case hubclient.DelegationStatusDispatched:
		return i18n.T("admin.a2a.status.dispatched")
	case hubclient.DelegationStatusRunning:
		return i18n.T("admin.a2a.status.running")
	case hubclient.DelegationStatusWaiting:
		return i18n.T("admin.a2a.status.waiting")
	case hubclient.DelegationStatusCompleted:
		return i18n.T("admin.a2a.status.completed")
	case hubclient.DelegationStatusFailed:
		return i18n.T("admin.a2a.status.failed")
	case hubclient.DelegationStatusTimedOut:
		return i18n.T("admin.a2a.status.timedOut")
	case hubclient.DelegationStatusCancelled:
		return i18n.T("admin.a2a.status.cancelled")
	default:
		return status
	}
}

func adminCollaborationModeLabel(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "delegate":
		return i18n.T("admin.a2a.mode.delegate")
	case "handoff":
		return i18n.T("admin.a2a.mode.handoff")
	case "consult":
		return i18n.T("admin.a2a.mode.consult")
	case "broadcast":
		return i18n.T("admin.a2a.mode.broadcast")
	default:
		return mode
	}
}

func adminMergeStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "none":
		return i18n.T("admin.a2a.merge.none")
	case "pending":
		return i18n.T("admin.a2a.merge.pending")
	case "applied", "merged":
		return i18n.T("admin.a2a.merge.applied")
	case "conflict":
		return i18n.T("admin.a2a.merge.conflict")
	case "rejected":
		return i18n.T("admin.a2a.merge.rejected")
	default:
		return status
	}
}

func adminTimelineEventLabel(event string) string {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "created":
		return i18n.T("admin.a2a.event.created")
	case "dispatched":
		return i18n.T("admin.a2a.event.dispatched")
	case "completed":
		return i18n.T("admin.a2a.event.completed")
	default:
		return event
	}
}
