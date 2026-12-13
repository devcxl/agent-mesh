package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminUsage renders the Phase B1 usage/cost surface: a period summary with a
// real budget bar, a grouped spend series and the typed record feed. It reads
// only persisted accounting rows; no chart or value is fabricated.
func (s *Shell) adminUsage(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Gap(2).Children(func() {
		ui.Text(c, i18n.T("admin.usage.title")).FontSize(12).Bold()
		ui.Text(c, i18n.T("admin.usage.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
	})

	s.adminUsageControls(c, st)
	s.adminUsageSummary(c, st)
	s.adminUsageSnapshots(c, st)
	s.adminUsageSeries(c, st)
	s.adminUsageRecords(c, st)
}

func (s *Shell) adminUsageControls(c *ui.Context, st app.State) {
	groups := adminUsageGroupValues()
	groupLabels := []string{
		i18n.T("admin.usage.group.model"),
		i18n.T("admin.usage.group.device"),
		i18n.T("admin.usage.group.day"),
		i18n.T("admin.usage.group.agent"),
	}
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("admin.usage.group")).FontSize(9).TextColor(c.Theme().TextMuted)
			idx := adminUsageGroupIndex(st.Admin.UsageGroupBy)
			ui.Segmented(c, &idx, groupLabels...).Width(360).OnChange(func() {
				if s.Actions != nil && idx >= 0 && idx < len(groups) {
					s.Actions.SetAdminUsageGroup(groups[idx])
				}
			})
		})
		ui.Field(c, i18n.T("admin.usage.periodStart"), func() {
			ui.TextInput(c, &s.adminUsageFrom).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Field(c, i18n.T("admin.usage.periodEnd"), func() {
			ui.TextInput(c, &s.adminUsageTo).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Button(c, i18n.T("admin.usage.apply")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SetAdminUsagePeriod(strings.TrimSpace(s.adminUsageFrom), strings.TrimSpace(s.adminUsageTo))
			}
		})
	})

	kinds := []string{hubclient.UsageKindAll, hubclient.UsageKindSession, hubclient.UsageKindMessage, hubclient.UsageKindDelegation}
	kindLabels := []string{
		i18n.T("admin.usage.kind.all"),
		i18n.T("admin.usage.kind.session"),
		i18n.T("admin.usage.kind.message"),
		i18n.T("admin.usage.kind.delegation"),
	}
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("admin.usage.kind")).FontSize(9).TextColor(c.Theme().TextMuted)
			idx := adminUsageKindIndex(st.Admin.UsageKind)
			ui.Segmented(c, &idx, kindLabels...).Width(360).OnChange(func() {
				if s.Actions != nil && idx >= 0 && idx < len(kinds) {
					s.Actions.SetAdminUsageKind(kinds[idx])
				}
			})
		})
	})
}

func (s *Shell) adminUsageSummary(c *ui.Context, st app.State) {
	t := c.Theme()
	summary := st.Admin.UsageSummary
	if st.Admin.UsageSummaryLoading && summary.GeneratedAt.IsZero() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.UsageSummaryErr != "" {
		ui.Text(c, st.Admin.UsageSummaryErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}

	ui.Box(c).FillWidth().Padding(10, 12).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, i18n.T("admin.usage.summary")).FontSize(11).Bold()
				ui.Badge(c, adminUsageSourceLabel(summary.Source)).FontSize(9)
			})
			ui.Row(c).FillWidth().Gap(18).Wrap().Children(func() {
				adminUsageStat(c, i18n.T("admin.usage.budget"), adminUsageBudgetLabel(summary))
				adminUsageStat(c, i18n.T("admin.usage.spent"), adminUSD(summary.TotalSpentUSD))
				adminUsageStat(c, i18n.T("admin.usage.reserved"), adminUSD(summary.ReservedUSD))
				adminUsageStat(c, i18n.T("admin.usage.utilization", adminPercent(summary.Utilization)), "")
				adminUsageStat(c, i18n.T("admin.usage.sessions", summary.SessionCount), "")
				adminUsageStat(c, i18n.T("admin.usage.messages", summary.MessageCount), "")
				adminUsageStat(c, i18n.T("admin.usage.delegationSpent", adminUSD(summary.DelegationSpentUSD)), "")
				adminUsageStat(c, i18n.T("admin.usage.delegationReserved", adminUSD(summary.DelegationReservedUSD)), "")
			})
			if !summary.Unlimited() {
				ui.Meter(c, summary.Utilization, 0, 1, nil).FillWidth().Label(i18n.T("admin.usage.budgetBar"))
			}
			if !summary.PeriodStart.IsZero() && !summary.PeriodEnd.IsZero() {
				ui.Text(c, i18n.T("admin.usage.period",
					i18n.FormatShortDateTime(summary.PeriodStart), i18n.FormatShortDateTime(summary.PeriodEnd))).
					FontSize(9).TextColor(t.TextMuted)
			}
		})
	})
}

func adminUsageStat(c *ui.Context, label, value string) {
	t := c.Theme()
	ui.Column(c).Gap(1).Children(func() {
		ui.Text(c, label).FontSize(9).TextColor(t.TextMuted).SingleLine()
		if value != "" {
			ui.Text(c, value).FontSize(11).Bold().SingleLine()
		}
	})
}

// adminUsageSnapshots renders immutable closed-period snapshots. Selecting a
// row loads the historical summary through the exact period window, which the
// Hub answers from the snapshot instead of live rows.
func (s *Shell) adminUsageSnapshots(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, i18n.T("admin.usage.snapshots.title")).FontSize(11).Bold()
			ui.Text(c, i18n.T("admin.usage.snapshots.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		})
		ui.Text(c, i18n.T("admin.usage.snapshots.count", st.Admin.UsageSnapshotTotal)).
			FontSize(9).TextColor(t.TextMuted)
	})
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.usage.snapshots.from"), func() {
			ui.TextInput(c, &s.adminUsageSnapshotFrom).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Field(c, i18n.T("admin.usage.snapshots.to"), func() {
			ui.TextInput(c, &s.adminUsageSnapshotTo).Placeholder("YYYY-MM-DD").Width(130)
		})
		ui.Button(c, i18n.T("admin.usage.snapshots.apply")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SetAdminUsageSnapshotFilter(
					strings.TrimSpace(s.adminUsageSnapshotFrom), strings.TrimSpace(s.adminUsageSnapshotTo))
			}
		})
		ui.Button(c, i18n.T("admin.usage.snapshots.reset")).OnClick(func() {
			s.adminUsageSnapshotFrom = ""
			s.adminUsageSnapshotTo = ""
			if s.Actions != nil {
				s.Actions.SetAdminUsageSnapshotFilter("", "")
			}
		})
		ui.Button(c, i18n.T("admin.usage.snapshots.live")).OnClick(func() {
			s.adminUsageFrom = ""
			s.adminUsageTo = ""
			if s.Actions != nil {
				s.Actions.SetAdminUsagePeriod("", "")
			}
		})
	})
	if st.Admin.UsageSnapshotsLoading && len(st.Admin.UsageSnapshots) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.UsageSnapshotsErr != "" {
		ui.Text(c, st.Admin.UsageSnapshotsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	snapshots := st.Admin.UsageSnapshots
	if len(snapshots) == 0 {
		ui.Text(c, i18n.T("admin.usage.snapshots.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	list := s.adminListFor(&s.adminUsageSnapshotList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(snapshots) {
			return snapshots[i].ID
		}
		return i
	}
	cols := []ui.TableColumn{
		{Title: i18n.T("admin.usage.snapshots.colPeriod"), Width: 230},
		{Title: i18n.T("admin.usage.snapshots.colTotal"), Width: 110},
		{Title: i18n.T("admin.usage.snapshots.colMessages"), Width: 110},
		{Title: i18n.T("admin.usage.snapshots.colDelegation"), Width: 110},
		{Title: i18n.T("admin.usage.snapshots.colCounts"), Width: 130},
		{Title: i18n.T("admin.usage.snapshots.colGenerated"), Width: 170},
		{Title: ""},
	}
	ui.Table(c, list, cols, len(snapshots), func(row, col int) {
		snapshot := snapshots[row]
		switch col {
		case 0:
			ui.Column(c).Gap(1).Children(func() {
				ui.Text(c, fmt.Sprintf("%s – %s",
					i18n.FormatShortDateTime(snapshot.PeriodStart),
					i18n.FormatShortDateTime(snapshot.PeriodEnd))).FontSize(10).SingleLine()
				ui.Badge(c, adminUsagePeriodKindLabel(snapshot.PeriodKind)).FontSize(9)
			})
		case 1:
			ui.Text(c, adminUSD(snapshot.TotalSpentUSD)).FontSize(10).SingleLine()
		case 2:
			ui.Text(c, adminUSD(snapshot.SettledMessageCostUSD)).FontSize(10).SingleLine()
		case 3:
			ui.Text(c, adminUSD(snapshot.DelegationSpentUSD)).FontSize(10).SingleLine()
		case 4:
			ui.Text(c, i18n.T("admin.usage.snapshots.countsValue",
				i18n.FormatNumber(snapshot.SessionCount), i18n.FormatNumber(snapshot.MessageCount))).
				FontSize(10).SingleLine()
		case 5:
			ui.Text(c, i18n.FormatShortDateTime(snapshot.GeneratedAt)).FontSize(10).SingleLine()
		case 6:
			ui.Button(c, i18n.T("admin.usage.snapshots.view")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ViewAdminUsageSnapshot(snapshot.PeriodStart, snapshot.PeriodEnd)
				}
			}).Label(i18n.T("admin.usage.snapshots.viewLabel", i18n.FormatShortDateTime(snapshot.PeriodStart)))
		}
	}).FillWidth()
	s.adminPager(c, "admin.usage.snapshots", st.Admin.UsageSnapshotOffset,
		st.Admin.UsageSnapshotTotal, adminUsageSnapshotPageSize, func(delta int) {
			if s.Actions != nil {
				s.Actions.SetAdminUsageSnapshotPage(delta)
			}
		})
}

func adminUsageSourceLabel(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case hubclient.UsageSourceSnapshot:
		return i18n.T("admin.usage.source.snapshot")
	default:
		return i18n.T("admin.usage.source.live")
	}
}

func adminUsagePeriodKindLabel(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "budget_period":
		return i18n.T("admin.usage.snapshots.kind.budget")
	case "calendar_month":
		return i18n.T("admin.usage.snapshots.kind.calendar")
	default:
		return kind
	}
}

func (s *Shell) adminUsageSeries(c *ui.Context, st app.State) {
	t := c.Theme()
	summary := st.Admin.UsageSummary
	ui.Text(c, i18n.T("admin.usage.series")).FontSize(11).Bold()
	if len(summary.Series) == 0 {
		ui.Text(c, i18n.T("admin.usage.seriesEmpty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	series := summary.Series
	list := s.adminListFor(&s.adminUsageSeriesList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(series) {
			return fmt.Sprintf("%s-%d", series[i].Key, i)
		}
		return i
	}
	cols := []ui.TableColumn{
		{Title: i18n.T("admin.usage.colKey"), Width: 260},
		{Title: i18n.T("admin.usage.colSpend"), Width: 130},
		{Title: i18n.T("admin.usage.colTokens"), Width: 160},
		{Title: i18n.T("admin.usage.colSessions"), Width: 100},
	}
	ui.Table(c, list, cols, len(series), func(row, col int) {
		point := series[row]
		switch col {
		case 0:
			ui.Text(c, adminGroupKeyLabel(summary, point.Key)).FontSize(10).SingleLine()
		case 1:
			ui.Text(c, adminUSD(point.SpentUSD)).FontSize(10).SingleLine()
		case 2:
			ui.Text(c, i18n.T("admin.usage.tokensValue",
				i18n.FormatNumber(point.InputTokens), i18n.FormatNumber(point.OutputTokens))).
				FontSize(10).SingleLine()
		case 3:
			ui.Text(c, i18n.FormatNumber(point.SessionCount)).FontSize(10).SingleLine()
		}
	}).FillWidth()
}

func (s *Shell) adminUsageRecords(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Text(c, i18n.T("admin.usage.records")).FontSize(11).Bold()
	if st.Admin.UsageRecordsLoading && len(st.Admin.UsageRecords) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.UsageRecordsErr != "" {
		ui.Text(c, st.Admin.UsageRecordsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	records := st.Admin.UsageRecords
	if len(records) == 0 {
		ui.Text(c, i18n.T("admin.usage.recordsEmpty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	list := s.adminListFor(&s.adminUsageRecordsList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(records) {
			return fmt.Sprintf("%s-%s", records[i].Kind, adminUsageRecordID(records[i]))
		}
		return i
	}
	cols := []ui.TableColumn{
		{Title: i18n.T("admin.usage.colKind"), Width: 100},
		{Title: i18n.T("admin.usage.colID"), Width: 250},
		{Title: i18n.T("admin.usage.colStatus"), Width: 110},
		{Title: i18n.T("admin.usage.colCost"), Width: 110},
		{Title: i18n.T("admin.usage.colCreated"), Width: 150},
		{Title: i18n.T("admin.usage.colSettled")},
	}
	ui.Table(c, list, cols, len(records), func(row, col int) {
		record := records[row]
		switch col {
		case 0:
			ui.Badge(c, adminUsageKindLabel(record.Kind)).FontSize(9)
		case 1:
			ui.Text(c, adminUsageRecordID(record)).FontSize(10).SingleLine()
		case 2:
			ui.Text(c, adminUsageRecordStatus(record)).FontSize(10).SingleLine()
		case 3:
			ui.Text(c, adminUSD(adminUsageRecordCost(record))).FontSize(10).SingleLine()
		case 4:
			ui.Text(c, adminUsageRecordCreated(record)).FontSize(10).SingleLine()
		case 5:
			ui.Text(c, adminUsageRecordSettled(record)).FontSize(10).SingleLine()
		}
	}).FillWidth()
	s.adminPager(c, "usage", st.Admin.UsageOffset, st.Admin.UsageTotal, adminUsagePageSize,
		func(delta int) {
			if s.Actions != nil {
				s.Actions.SetAdminUsagePage(delta)
			}
		})
}

func adminUsageGroupValues() []string {
	return []string{
		hubclient.UsageGroupModel,
		hubclient.UsageGroupDevice,
		hubclient.UsageGroupDay,
		hubclient.UsageGroupAgent,
	}
}

func adminUsageGroupIndex(group string) int {
	for i, candidate := range adminUsageGroupValues() {
		if candidate == strings.ToLower(strings.TrimSpace(group)) {
			return i
		}
	}
	return 0
}

func adminUsageKindIndex(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case hubclient.UsageKindSession:
		return 1
	case hubclient.UsageKindMessage:
		return 2
	case hubclient.UsageKindDelegation:
		return 3
	default:
		return 0
	}
}

func adminUsageKindLabel(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case hubclient.UsageKindSession:
		return i18n.T("admin.usage.kind.session")
	case hubclient.UsageKindMessage:
		return i18n.T("admin.usage.kind.message")
	case hubclient.UsageKindDelegation:
		return i18n.T("admin.usage.kind.delegation")
	default:
		return kind
	}
}

func adminUsageRecordID(record hubclient.UsageRecord) string {
	switch record.Kind {
	case hubclient.UsageKindSession:
		if record.Session != nil {
			return record.Session.ID
		}
	case hubclient.UsageKindMessage:
		if record.Message != nil {
			return record.Message.ID
		}
	case hubclient.UsageKindDelegation:
		if record.Delegation != nil {
			return record.Delegation.ID
		}
	}
	return ""
}

func adminUsageRecordStatus(record hubclient.UsageRecord) string {
	switch record.Kind {
	case hubclient.UsageKindSession:
		if record.Session != nil {
			return record.Session.Status
		}
	case hubclient.UsageKindMessage:
		if record.Message != nil {
			return record.Message.Status
		}
	case hubclient.UsageKindDelegation:
		if record.Delegation != nil {
			return record.Delegation.Status
		}
	}
	return ""
}

func adminUsageRecordCost(record hubclient.UsageRecord) string {
	switch record.Kind {
	case hubclient.UsageKindSession:
		if record.Session != nil {
			return record.Session.SpentUSD
		}
	case hubclient.UsageKindMessage:
		if record.Message != nil {
			return record.Message.CostUSD
		}
	case hubclient.UsageKindDelegation:
		if record.Delegation != nil {
			return record.Delegation.SpentUSD
		}
	}
	return ""
}

func adminUsageRecordCreated(record hubclient.UsageRecord) string {
	switch record.Kind {
	case hubclient.UsageKindSession:
		if record.Session != nil {
			return i18n.FormatShortDateTime(record.Session.CreatedAt)
		}
	case hubclient.UsageKindMessage:
		if record.Message != nil {
			return i18n.FormatShortDateTime(record.Message.CreatedAt)
		}
	case hubclient.UsageKindDelegation:
		if record.Delegation != nil {
			return i18n.FormatShortDateTime(record.Delegation.CreatedAt)
		}
	}
	return ""
}

func adminUsageRecordSettled(record hubclient.UsageRecord) string {
	switch record.Kind {
	case hubclient.UsageKindMessage:
		if record.Message != nil && !record.Message.SettledAt.IsZero() {
			return i18n.FormatShortDateTime(record.Message.SettledAt)
		}
	case hubclient.UsageKindDelegation:
		if record.Delegation != nil && !record.Delegation.CompletedAt.IsZero() {
			return i18n.FormatShortDateTime(record.Delegation.CompletedAt)
		}
	}
	return i18n.T("admin.usage.emptyValue")
}

func adminGroupKeyLabel(summary hubclient.UsageSummary, key string) string {
	if strings.TrimSpace(key) == "" {
		return i18n.T("admin.usage.emptyValue")
	}
	return key
}

func adminUsageBudgetLabel(summary hubclient.UsageSummary) string {
	if summary.Unlimited() {
		return i18n.T("admin.usage.unlimited")
	}
	return adminUSD(summary.BudgetUSD)
}

func adminUSD(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return i18n.T("admin.usage.emptyValue")
	}
	return trimmed
}

func adminPercent(utilization float64) string {
	if utilization < 0 {
		utilization = 0
	}
	if utilization > 1 {
		utilization = 1
	}
	return fmt.Sprintf("%.0f", utilization*100)
}
