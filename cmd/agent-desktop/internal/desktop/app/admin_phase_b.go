package app

import (
	"context"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// Phase B admin surfaces (issue #123): usage/cost, memory management and the
// read-only A2A monitor. Every read is stale-guarded by updateAdmin; every
// mutation is authorized by the Hub even when the UI hides a control.

const (
	adminUsageRecordsPageSize  = 20
	adminUsageSnapshotPageSize = 20
	adminMemoryPageSize        = 20
	adminDelegationPageSize    = 20
	adminNotificationPageSize  = 20

	adminDateLayout = "2006-01-02"
)

// adminParseDate accepts an empty value (no bound) and otherwise parses a
// YYYY-MM-DD UTC day from the date input. Unparseable input is treated as no
// bound rather than fabricating a window.
func adminParseDate(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	t, err := time.Parse(adminDateLayout, trimmed)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// adminParseDateEnd turns a YYYY-MM-DD day into the exclusive start of the
// following UTC day, so a range that includes the typed day includes it.
func adminParseDateEnd(raw string) time.Time {
	start := adminParseDate(raw)
	if start.IsZero() {
		return time.Time{}
	}
	return start.AddDate(0, 0, 1)
}

// adminUsageGroupValues are the segmented control's order.
func adminUsageGroupValues() []string {
	return []string{
		hubclient.UsageGroupModel,
		hubclient.UsageGroupDevice,
		hubclient.UsageGroupDay,
		hubclient.UsageGroupAgent,
	}
}

// refreshAdminPhaseB loads usage, memory and A2A data with the last submitted
// filters. It runs inside RefreshAdmin's goroutine so a workspace/section
// switch cannot interleave with a stale response.
func (a *App) refreshAdminPhaseB(ctx context.Context, api AdminAPI, workspaceID string, epoch uint64, systemAdmin bool) {
	a.mu.Lock()
	usage := hubclient.UsageSummaryInput{
		WorkspaceID: workspaceID,
		GroupBy:     a.state.Admin.UsageGroupBy,
	}
	usageStart := adminParseDate(a.state.Admin.UsageFrom)
	usageEnd := adminParseDateEnd(a.state.Admin.UsageTo)
	usage.PeriodStart = usageStart
	usage.PeriodEnd = usageEnd
	if !a.state.Admin.UsageSummaryStart.IsZero() || !a.state.Admin.UsageSummaryEnd.IsZero() {
		usage.PeriodStart = a.state.Admin.UsageSummaryStart
		usage.PeriodEnd = a.state.Admin.UsageSummaryEnd
	}
	usageRecords := hubclient.ListUsageRecordsInput{
		WorkspaceID: workspaceID,
		Kind:        a.state.Admin.UsageKind,
		From:        usageStart,
		To:          usageEnd,
		Limit:       adminUsageRecordsPageSize,
		Offset:      a.state.Admin.UsageOffset,
	}
	listMemories := hubclient.ListMemoriesInput{
		WorkspaceID:       workspaceID,
		Scope:             a.state.Admin.MemoryScope,
		MemoryType:        a.state.Admin.MemoryType,
		TrustLevel:        a.state.Admin.MemoryTrust,
		IncludeSuperseded: a.state.Admin.MemoryIncludeSuperseded,
		Query:             a.state.Admin.MemoryQuery,
		Limit:             adminMemoryPageSize,
		Offset:            a.state.Admin.MemoryOffset,
	}
	delegation := hubclient.ListDelegationsInput{
		WorkspaceID:     workspaceID,
		ParentSessionID: a.state.Admin.DelegationParent,
		TargetAgentID:   a.state.Admin.DelegationTarget,
		From:            adminParseDate(a.state.Admin.DelegationFrom),
		To:              adminParseDateEnd(a.state.Admin.DelegationTo),
		Limit:           adminDelegationPageSize,
		Offset:          a.state.Admin.DelegationOffset,
	}
	if status := a.state.Admin.DelegationStatus; status != "" && status != hubclient.DelegationStatusAll {
		delegation.Statuses = []string{status}
	}
	deliveries := hubclient.ListNotificationDeliveriesInput{
		WorkspaceID: workspaceID,
		ChannelID:   a.state.Admin.NotificationChannelID,
		Status:      a.state.Admin.NotificationStatus,
		From:        adminParseDate(a.state.Admin.NotificationFrom),
		To:          adminParseDateEnd(a.state.Admin.NotificationTo),
		Limit:       adminNotificationPageSize,
		Offset:      a.state.Admin.NotificationOffset,
	}
	snapshots := hubclient.ListUsageSnapshotsInput{
		WorkspaceID: workspaceID,
		PeriodStart: adminParseDate(a.state.Admin.UsageSnapshotFrom),
		PeriodEnd:   adminParseDateEnd(a.state.Admin.UsageSnapshotTo),
		Limit:       adminUsageSnapshotPageSize,
		Offset:      a.state.Admin.UsageSnapshotOffset,
	}
	delegations := a.delegations
	a.mu.Unlock()

	if !systemAdmin && listMemories.Scope == hubclient.MemoryScopeGlobal {
		// The Hub would deny a global-only listing; fall back to the workspace
		// scope instead of showing a permission error for a hidden control.
		listMemories.Scope = hubclient.MemoryScopeWorkspace
	}
	if listMemories.Scope == hubclient.MemoryScopeGlobal {
		listMemories.WorkspaceID = ""
	}

	a.refreshAdminUsage(ctx, api, workspaceID, epoch, usage, usageRecords)
	a.refreshAdminUsageSnapshots(ctx, api, workspaceID, epoch, snapshots)
	a.refreshAdminMemory(ctx, api, workspaceID, epoch, listMemories)
	a.refreshAdminNotifications(ctx, api, workspaceID, epoch, deliveries)
	a.refreshAdminDelegations(ctx, delegations, epoch, delegation)
	a.refreshAdminAudit(ctx, api, workspaceID, epoch)
}

func (a *App) refreshAdminNotifications(ctx context.Context, api AdminAPI, workspaceID string, epoch uint64, in hubclient.ListNotificationDeliveriesInput) {
	page, err := api.ListNotificationDeliveries(ctx, in)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.NotificationsLoading = false
			s.Admin.NotificationsErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
		return
	}
	a.updateAdmin(workspaceID, epoch, func(s *State) {
		s.Admin.Notifications = page.Deliveries
		s.Admin.NotificationTotal = page.Total
		s.Admin.NotificationsLoading = false
		s.Admin.NotificationsErr = ""
	})
}

func (a *App) refreshAdminUsageSnapshots(ctx context.Context, api AdminAPI, workspaceID string, epoch uint64, in hubclient.ListUsageSnapshotsInput) {
	page, err := api.ListUsageSnapshots(ctx, in)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.UsageSnapshotsLoading = false
			s.Admin.UsageSnapshotsErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
		return
	}
	a.updateAdmin(workspaceID, epoch, func(s *State) {
		s.Admin.UsageSnapshots = page.Snapshots
		s.Admin.UsageSnapshotTotal = page.Total
		s.Admin.UsageSnapshotsLoading = false
		s.Admin.UsageSnapshotsErr = ""
	})
}

func (a *App) refreshAdminUsage(ctx context.Context, api AdminAPI, workspaceID string, epoch uint64, summaryIn hubclient.UsageSummaryInput, recordsIn hubclient.ListUsageRecordsInput) {
	summary, err := api.GetUsageSummary(ctx, summaryIn)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.UsageSummaryLoading = false
			s.Admin.UsageSummaryErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
	} else {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.UsageSummary = summary
			s.Admin.UsageSummaryLoading = false
			s.Admin.UsageSummaryErr = ""
		})
	}
	page, err := api.ListUsageRecords(ctx, recordsIn)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.UsageRecordsLoading = false
			s.Admin.UsageRecordsErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
		return
	}
	a.updateAdmin(workspaceID, epoch, func(s *State) {
		s.Admin.UsageRecords = page.Records
		s.Admin.UsageTotal = page.Total
		s.Admin.UsageRecordsLoading = false
		s.Admin.UsageRecordsErr = ""
	})
}

func (a *App) refreshAdminMemory(ctx context.Context, api AdminAPI, workspaceID string, epoch uint64, in hubclient.ListMemoriesInput) {
	page, err := api.ListMemories(ctx, in)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.MemoryLoading = false
			s.Admin.MemoryErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
		return
	}
	a.updateAdmin(workspaceID, epoch, func(s *State) {
		s.Admin.Memories = page.Memories
		s.Admin.MemoryTotal = page.Total
		s.Admin.MemoryLoading = false
		s.Admin.MemoryErr = ""
	})
}

func (a *App) refreshAdminDelegations(ctx context.Context, api DelegationAPI, epoch uint64, in hubclient.ListDelegationsInput) {
	workspaceID := in.WorkspaceID
	if api == nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.DelegationsLoading = false
			s.Admin.DelegationsErr = i18n.T("admin.error.service")
		})
		return
	}
	page, err := api.ListDelegations(ctx, in)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.DelegationsLoading = false
			s.Admin.DelegationsErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
		return
	}
	a.updateAdmin(workspaceID, epoch, func(s *State) {
		s.Admin.Delegations = page.Delegations
		s.Admin.DelegationTotal = page.Total
		s.Admin.DelegationsLoading = false
		s.Admin.DelegationsErr = ""
	})
}

// --- Usage filters ---------------------------------------------------------

// SetAdminUsageGroup switches the series grouping and reloads.
func (a *App) SetAdminUsageGroup(group string) {
	a.update(func(s *State) {
		s.Admin.UsageGroupBy = strings.ToLower(strings.TrimSpace(group))
		s.Admin.UsageOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminUsagePeriod applies the date window and reloads. A manual window is
// always live aggregation, so any snapshot override is cleared.
func (a *App) SetAdminUsagePeriod(from, to string) {
	a.update(func(s *State) {
		s.Admin.UsageFrom = strings.TrimSpace(from)
		s.Admin.UsageTo = strings.TrimSpace(to)
		s.Admin.UsageOffset = 0
		s.Admin.UsageSummaryStart = time.Time{}
		s.Admin.UsageSummaryEnd = time.Time{}
	})
	a.RefreshAdmin()
}

// ViewAdminUsageSnapshot loads the summary for one exact closed period. The
// Hub answers from the immutable snapshot when the window matches; the
// date-input strings are kept in sync for display.
func (a *App) ViewAdminUsageSnapshot(start, end time.Time) {
	if start.IsZero() || end.IsZero() {
		return
	}
	a.update(func(s *State) {
		s.Admin.UsageSummaryStart = start.UTC()
		s.Admin.UsageSummaryEnd = end.UTC()
		s.Admin.UsageFrom = start.UTC().Format(adminDateLayout)
		s.Admin.UsageTo = end.UTC().Add(-time.Second).Format(adminDateLayout)
		s.Admin.UsageOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminUsageSnapshotFilter applies the snapshot period filters and reloads.
func (a *App) SetAdminUsageSnapshotFilter(from, to string) {
	a.update(func(s *State) {
		s.Admin.UsageSnapshotFrom = strings.TrimSpace(from)
		s.Admin.UsageSnapshotTo = strings.TrimSpace(to)
		s.Admin.UsageSnapshotOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminUsageSnapshotPage moves the snapshot list by delta pages.
func (a *App) SetAdminUsageSnapshotPage(delta int) {
	a.mu.Lock()
	offset := int(a.state.Admin.UsageSnapshotOffset) + delta*adminUsageSnapshotPageSize
	total := int(a.state.Admin.UsageSnapshotTotal)
	if offset < 0 {
		offset = 0
	}
	if offset > total && total > 0 {
		offset = ((total - 1) / adminUsageSnapshotPageSize) * adminUsageSnapshotPageSize
	}
	a.mu.Unlock()
	a.update(func(s *State) { s.Admin.UsageSnapshotOffset = int32(offset) })
	a.RefreshAdmin()
}

// SetAdminNotificationFilter applies the delivery history filters and reloads.
func (a *App) SetAdminNotificationFilter(channelID, status, from, to string) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = hubclient.DeliveryStatusAll
	}
	a.update(func(s *State) {
		s.Admin.NotificationChannelID = strings.TrimSpace(channelID)
		s.Admin.NotificationStatus = status
		s.Admin.NotificationFrom = strings.TrimSpace(from)
		s.Admin.NotificationTo = strings.TrimSpace(to)
		s.Admin.NotificationOffset = 0
	})
	a.RefreshAdmin()
}

// ResetAdminNotificationFilters clears the history filters and reloads.
func (a *App) ResetAdminNotificationFilters() {
	a.update(func(s *State) {
		s.Admin.NotificationChannelID = ""
		s.Admin.NotificationStatus = hubclient.DeliveryStatusAll
		s.Admin.NotificationFrom = ""
		s.Admin.NotificationTo = ""
		s.Admin.NotificationOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminNotificationPage moves the delivery history by delta pages.
func (a *App) SetAdminNotificationPage(delta int) {
	a.mu.Lock()
	offset := int(a.state.Admin.NotificationOffset) + delta*adminNotificationPageSize
	total := int(a.state.Admin.NotificationTotal)
	if offset < 0 {
		offset = 0
	}
	if offset > total && total > 0 {
		offset = ((total - 1) / adminNotificationPageSize) * adminNotificationPageSize
	}
	a.mu.Unlock()
	a.update(func(s *State) { s.Admin.NotificationOffset = int32(offset) })
	a.RefreshAdmin()
}

// SetAdminUsageKind filters the usage feed by record kind.
func (a *App) SetAdminUsageKind(kind string) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = hubclient.UsageKindAll
	}
	a.update(func(s *State) {
		s.Admin.UsageKind = kind
		s.Admin.UsageOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminUsagePage moves the usage feed page by delta pages.
func (a *App) SetAdminUsagePage(delta int) {
	a.mu.Lock()
	offset := int(a.state.Admin.UsageOffset) + delta*adminUsageRecordsPageSize
	total := int(a.state.Admin.UsageTotal)
	if offset < 0 {
		offset = 0
	}
	if offset > total && total > 0 {
		offset = ((total - 1) / adminUsageRecordsPageSize) * adminUsageRecordsPageSize
	}
	a.mu.Unlock()
	a.update(func(s *State) { s.Admin.UsageOffset = int32(offset) })
	a.RefreshAdmin()
}

// --- Memory filters and mutations -----------------------------------------

// SetAdminMemoryScope switches workspace/global scope and reloads.
func (a *App) SetAdminMemoryScope(scope string) {
	a.update(func(s *State) {
		s.Admin.MemoryScope = strings.ToLower(strings.TrimSpace(scope))
		s.Admin.MemoryOffset = 0
		s.Admin.MemorySearchActive = false
		s.Admin.MemorySearchResults = nil
	})
	a.RefreshAdmin()
}

// SetAdminMemoryFilter applies type/trust/include-superseded filters and reloads.
func (a *App) SetAdminMemoryFilter(memoryType, trust string, includeSuperseded bool) {
	a.update(func(s *State) {
		s.Admin.MemoryType = normalizeAdminFilter(memoryType)
		s.Admin.MemoryTrust = normalizeAdminFilter(trust)
		s.Admin.MemoryIncludeSuperseded = includeSuperseded
		s.Admin.MemoryOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminMemoryQuery applies the content substring filter and reloads.
func (a *App) SetAdminMemoryQuery(query string) {
	a.update(func(s *State) {
		s.Admin.MemoryQuery = strings.TrimSpace(query)
		s.Admin.MemoryOffset = 0
		s.Admin.MemorySearchActive = false
		s.Admin.MemorySearchResults = nil
	})
	a.RefreshAdmin()
}

// SetAdminMemoryPage moves the memory list page by delta pages.
func (a *App) SetAdminMemoryPage(delta int) {
	a.mu.Lock()
	offset := int(a.state.Admin.MemoryOffset) + delta*adminMemoryPageSize
	total := int(a.state.Admin.MemoryTotal)
	if offset < 0 {
		offset = 0
	}
	if offset > total && total > 0 {
		offset = ((total - 1) / adminMemoryPageSize) * adminMemoryPageSize
	}
	a.mu.Unlock()
	a.update(func(s *State) { s.Admin.MemoryOffset = int32(offset) })
	a.RefreshAdmin()
}

// SearchAdminMemories runs the hybrid retriever for the current workspace and
// keeps the scored hits separate from the list until cleared.
func (a *App) SearchAdminMemories(query string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	query = strings.TrimSpace(query)
	if query == "" {
		a.update(func(s *State) { s.Admin.MemorySearchErr = i18n.T("admin.memory.searchRequired") })
		return
	}
	trust := hubclient.MemoryFilterAll
	a.update(func(s *State) {
		s.Admin.MemorySearchQuery = query
		s.Admin.MemorySearchLoading = true
		s.Admin.MemorySearchErr = ""
		s.Admin.MemorySearchActive = true
		s.Admin.MemorySearchMode = ""
		s.Admin.MemorySearchDegraded = ""
		trust = s.Admin.MemoryTrust
	})
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		result, err := api.SearchMemories(ctx, hubclient.SearchMemoriesInput{
			WorkspaceID: workspaceID,
			Query:       query,
			Limit:       50,
			TrustLevel:  trust,
		})
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.MemorySearchLoading = false
				s.Admin.MemorySearchErr = i18n.T("admin.error.search", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.MemorySearchResults = result.Memories
			s.Admin.MemorySearchMode = result.SearchMode
			s.Admin.MemorySearchDegraded = result.DegradedReason
			s.Admin.MemorySearchLoading = false
			s.Admin.MemorySearchErr = ""
		})
	}()
}

// ClearAdminMemorySearch returns the section to the plain list.
func (a *App) ClearAdminMemorySearch() {
	a.update(func(s *State) {
		s.Admin.MemorySearchActive = false
		s.Admin.MemorySearchResults = nil
		s.Admin.MemorySearchQuery = ""
		s.Admin.MemorySearchMode = ""
		s.Admin.MemorySearchDegraded = ""
		s.Admin.MemorySearchErr = ""
	})
}

// SetAdminMemoryReembedLimit selects the bounded batch size (50 or 100).
func (a *App) SetAdminMemoryReembedLimit(limit int32) {
	if limit != 50 && limit != 100 {
		limit = 50
	}
	a.update(func(s *State) { s.Admin.MemoryReembedLimit = limit })
}

// RequestReembedMemories opens the confirmation for a re-embed batch.
func (a *App) RequestReembedMemories(limit int32) {
	if limit != 50 && limit != 100 {
		limit = 50
	}
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmReembed, ReembedLimit: limit}
	})
}

// ReembedMemories runs one idempotent re-embed batch. adminContext already
// rejects users who are not a system or workspace owner/admin; the Hub
// re-checks the same rule.
func (a *App) ReembedMemories(limit int32) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	if limit != 50 && limit != 100 {
		limit = 50
	}
	a.update(func(s *State) {
		s.Admin.Err = ""
		s.Admin.Notice = ""
		s.Admin.MemoryReembedLoading = true
		s.Admin.MemoryReembedResult = nil
	})
	go func() {
		ctx, cancel := a.actionContext(60 * time.Second)
		defer cancel()
		result, err := api.ReembedMemories(ctx, workspaceID, limit)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.MemoryReembedLoading = false
				s.Admin.Err = adminMemoryError("admin.error.reembed", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.MemoryReembedLoading = false
			s.Admin.MemoryReembedResult = &result
			s.Admin.Notice = i18n.T("admin.notice.memoryReembedded",
				result.Processed, result.Ready, result.Failed, result.Skipped)
		})
		a.RefreshAdmin()
	}()
}

// VerifyMemory sets a memory's trust level. global selects the system scope.
func (a *App) VerifyMemory(memoryID, trust string, global bool) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	memoryID = strings.TrimSpace(memoryID)
	if memoryID == "" {
		return
	}
	if !a.memoryGlobalAllowed(global) {
		return
	}
	scope := workspaceID
	if global {
		scope = ""
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		updated, err := api.VerifyMemory(ctx, scope, memoryID, trust, key)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminMemoryError("admin.error.verifyMemory", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.memoryVerified", adminTrustLabel(updated.TrustLevel))
		})
		a.RefreshAdmin()
	}()
}

// RequestDeleteMemory opens the memory deletion confirmation.
func (a *App) RequestDeleteMemory(memoryID string, global bool) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmDeleteMemory, MemoryID: memoryID, MemoryGlobal: global}
	})
}

// DeleteMemory soft-deletes a memory after confirmation.
func (a *App) DeleteMemory(memoryID string, global bool) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	memoryID = strings.TrimSpace(memoryID)
	if memoryID == "" {
		return
	}
	if !a.memoryGlobalAllowed(global) {
		return
	}
	scope := workspaceID
	if global {
		scope = ""
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		deleted, err := api.DeleteMemory(ctx, scope, memoryID, key)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminMemoryError("admin.error.deleteMemory", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			if deleted {
				s.Admin.Notice = i18n.T("admin.notice.memoryDeleted")
			} else {
				s.Admin.Notice = i18n.T("admin.notice.memoryAlreadyGone")
			}
		})
		a.RefreshAdmin()
	}()
}

// --- A2A monitor -----------------------------------------------------------

// SetAdminDelegationFilter applies status/parent/target/date filters.
func (a *App) SetAdminDelegationFilter(status, parent, target, from, to string) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = hubclient.DelegationStatusAll
	}
	a.update(func(s *State) {
		s.Admin.DelegationStatus = status
		s.Admin.DelegationParent = strings.TrimSpace(parent)
		s.Admin.DelegationTarget = strings.TrimSpace(target)
		s.Admin.DelegationFrom = strings.TrimSpace(from)
		s.Admin.DelegationTo = strings.TrimSpace(to)
		s.Admin.DelegationOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminDelegationPage moves the delegation list page by delta pages.
func (a *App) SetAdminDelegationPage(delta int) {
	a.mu.Lock()
	offset := int(a.state.Admin.DelegationOffset) + delta*adminDelegationPageSize
	total := int(a.state.Admin.DelegationTotal)
	if offset < 0 {
		offset = 0
	}
	if offset > total && total > 0 {
		offset = ((total - 1) / adminDelegationPageSize) * adminDelegationPageSize
	}
	a.mu.Unlock()
	a.update(func(s *State) { s.Admin.DelegationOffset = int32(offset) })
	a.RefreshAdmin()
}

// SelectDelegation loads one delegation's detail drawer. It is read-only.
func (a *App) SelectDelegation(delegationID string) {
	a.mu.Lock()
	api := a.delegations
	workspaceID := a.state.CurrentWorkspace
	epoch := a.adminEpoch
	a.mu.Unlock()
	delegationID = strings.TrimSpace(delegationID)
	if api == nil || workspaceID == "" || delegationID == "" {
		return
	}
	a.update(func(s *State) {
		s.Admin.DelegationDetailID = delegationID
		s.Admin.DelegationDetail = nil
		s.Admin.DelegationDetailLoading = true
		s.Admin.DelegationDetailErr = ""
	})
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		detail, err := api.GetDelegation(ctx, workspaceID, delegationID)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				if s.Admin.DelegationDetailID != delegationID {
					return
				}
				s.Admin.DelegationDetailLoading = false
				s.Admin.DelegationDetailErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			if s.Admin.DelegationDetailID != delegationID {
				return
			}
			s.Admin.DelegationDetail = &detail
			s.Admin.DelegationDetailLoading = false
			s.Admin.DelegationDetailErr = ""
		})
	}()
}

// CloseDelegationDetail closes the detail drawer.
func (a *App) CloseDelegationDetail() {
	a.update(func(s *State) {
		s.Admin.DelegationDetailID = ""
		s.Admin.DelegationDetail = nil
		s.Admin.DelegationDetailErr = ""
		s.Admin.DelegationDetailLoading = false
	})
}

// memoryGlobalAllowed gates global memory mutations to system owner/admin. The
// UI hides the controls; this check stops a workspace admin's action from
// reaching the Hub with an empty scope.
func (a *App) memoryGlobalAllowed(global bool) bool {
	if !global {
		return true
	}
	a.mu.Lock()
	system := a.state.SystemAdmin()
	a.mu.Unlock()
	if !system {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.forbidden") })
		return false
	}
	return true
}

func normalizeAdminFilter(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if trimmed == "" {
		return hubclient.MemoryFilterAll
	}
	return trimmed
}

func adminTrustLabel(trust string) string {
	switch strings.ToLower(strings.TrimSpace(trust)) {
	case hubclient.MemoryTrustVerified:
		return i18n.T("admin.memory.trust.verified")
	case hubclient.MemoryTrustAgentInferred:
		return i18n.T("admin.memory.trust.agentInferred")
	default:
		return i18n.T("admin.memory.trust.unverified")
	}
}

func adminMemoryError(key string, err error) string {
	if hubclient.IsPermissionDenied(err) {
		return i18n.T("admin.error.forbidden")
	}
	return i18n.T(key, hubclient.DescribeError(err))
}
