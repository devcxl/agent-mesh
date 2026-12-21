package app

import (
	"errors"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func waitAdminHistory(t *testing.T, a *App) {
	t.Helper()
	waitFor(t, "admin history loaded", func() bool {
		st := a.State().Admin
		return !st.NotificationsLoading && !st.UsageSnapshotsLoading
	})
}

func TestAdminNotificationDeliveryFiltersAndPagination(t *testing.T) {
	admin := &fakeAdmin{
		deliveries: []hubclient.NotificationDelivery{{
			ID: "del-1", ChannelID: "ch-1", ChannelType: "webhook",
			ChannelName: "e2e-notify", EventType: "notification.test",
			Status: hubclient.DeliveryStatusDelivered, Attempt: 1,
			RecipientHint: "webhook e2e-notify",
		}},
		deliveryTotal: 45,
	}
	a := newAdminSectionsApp(t, admin, &fakeDelegations{}, ownerProfile())
	a.RefreshAdmin()
	waitAdminHistory(t, a)

	view := admin.inspect()
	if view.lastDeliveryInput.WorkspaceID != "ws-1" ||
		view.lastDeliveryInput.Limit != adminNotificationPageSize ||
		view.lastDeliveryInput.Offset != 0 ||
		view.lastDeliveryInput.Status != hubclient.DeliveryStatusAll {
		t.Fatalf("default delivery input = %+v", view.lastDeliveryInput)
	}
	if st := a.State().Admin; len(st.Notifications) != 1 || st.NotificationTotal != 45 {
		t.Fatalf("notification state = rows %d total %d", len(st.Notifications), st.NotificationTotal)
	}

	a.SetAdminNotificationFilter("ch-1", hubclient.DeliveryStatusFailed, "2026-01-01", "2026-01-02")
	waitFor(t, "delivery filtered", func() bool {
		in := admin.inspect().lastDeliveryInput
		return in.ChannelID == "ch-1" && in.Status == hubclient.DeliveryStatusFailed &&
			in.From.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) &&
			in.To.Equal(time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)) && in.Offset == 0
	})

	calls := admin.inspect().deliveryCalls
	a.SetAdminNotificationPage(1)
	waitFor(t, "delivery next page", func() bool {
		view := admin.inspect()
		return view.deliveryCalls > calls && view.lastDeliveryInput.Offset == adminNotificationPageSize
	})

	calls = admin.inspect().deliveryCalls
	a.ResetAdminNotificationFilters()
	waitFor(t, "delivery reset", func() bool {
		view := admin.inspect()
		return view.deliveryCalls > calls && view.lastDeliveryInput.ChannelID == "" &&
			view.lastDeliveryInput.Status == hubclient.DeliveryStatusAll &&
			view.lastDeliveryInput.Offset == 0
	})
}

func TestAdminUsageSnapshotsAndSourceOverride(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	admin := &fakeAdmin{
		usageSummary: hubclient.UsageSummary{TotalSpentUSD: "1.750000", Source: hubclient.UsageSourceSnapshot},
		usageSnapshots: []hubclient.UsageSnapshot{{
			ID: "snap-1", PeriodKind: "budget_period", PeriodStart: start, PeriodEnd: end,
			TotalSpentUSD: "1.750000", SessionCount: 2, MessageCount: 3,
		}},
		usageSnapshotTotal: 45,
	}
	a := newAdminSectionsApp(t, admin, &fakeDelegations{}, ownerProfile())
	a.RefreshAdmin()
	waitAdminHistory(t, a)

	view := admin.inspect()
	if view.lastSnapshotInput.WorkspaceID != "ws-1" ||
		view.lastSnapshotInput.Limit != adminUsageSnapshotPageSize || view.lastSnapshotInput.Offset != 0 {
		t.Fatalf("default snapshot input = %+v", view.lastSnapshotInput)
	}
	if st := a.State().Admin; len(st.UsageSnapshots) != 1 || st.UsageSnapshotTotal != 45 ||
		st.UsageSummary.Source != hubclient.UsageSourceSnapshot {
		t.Fatalf("snapshot state = %+v", st)
	}

	a.ViewAdminUsageSnapshot(start, end)
	waitFor(t, "snapshot summary window", func() bool {
		in := admin.inspect().lastUsageSummaryInput
		return in.PeriodStart.Equal(start) && in.PeriodEnd.Equal(end)
	})
	if st := a.State().Admin; !st.UsageSummaryStart.Equal(start) || !st.UsageSummaryEnd.Equal(end) ||
		st.UsageFrom != "2026-01-01" || st.UsageTo != "2026-01-31" {
		t.Fatalf("snapshot override state = %+v", st)
	}

	// A manual period clears the exact override and goes back to live dates.
	a.SetAdminUsagePeriod("2026-02-01", "2026-02-02")
	waitFor(t, "manual live window", func() bool {
		in := admin.inspect().lastUsageSummaryInput
		return in.PeriodStart.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) &&
			in.PeriodEnd.Equal(time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC))
	})
	if st := a.State().Admin; !st.UsageSummaryStart.IsZero() || !st.UsageSummaryEnd.IsZero() {
		t.Fatalf("manual window kept override: %+v", st)
	}

	a.SetAdminUsageSnapshotPage(1)
	waitFor(t, "snapshot page 2", func() bool {
		return admin.inspect().lastSnapshotInput.Offset == adminUsageSnapshotPageSize
	})
}

func TestAdminReembedRBACAndResult(t *testing.T) {
	admin := &fakeAdmin{reembedResult: hubclient.ReembedResult{Processed: 2, Ready: 1, Skipped: 1}}
	a := newAdminSectionsApp(t, admin, &fakeDelegations{}, ownerProfile())
	a.RefreshAdmin()
	waitAdminHistory(t, a)

	a.SetAdminMemoryReembedLimit(100)
	if got := a.State().Admin.MemoryReembedLimit; got != 100 {
		t.Fatalf("reembed limit = %d, want 100", got)
	}
	a.RequestReembedMemories(100)
	confirm := a.State().Admin.Confirm
	if confirm == nil || confirm.Kind != AdminConfirmReembed || confirm.ReembedLimit != 100 {
		t.Fatalf("reembed confirm = %+v", confirm)
	}
	a.ConfirmAdmin()
	waitFor(t, "reembed dispatched", func() bool {
		view := admin.inspect()
		return view.reembedCalls == 1 && view.reembedWS == "ws-1" && view.reembedLimit == 100 &&
			a.State().Admin.MemoryReembedResult != nil
	})
	if st := a.State().Admin; st.MemoryReembedResult.Processed != 2 || st.MemoryReembedResult.Ready != 1 ||
		st.MemoryReembedResult.Skipped != 1 || st.Notice == "" {
		t.Fatalf("reembed state = %+v", st)
	}

	// No embedder: the Hub fails closed and the app surfaces the error.
	admin.reembedErr = errors.New("embedding disabled")
	a.RequestReembedMemories(50)
	a.ConfirmAdmin()
	waitFor(t, "reembed error", func() bool {
		return admin.inspect().reembedCalls == 2 && a.State().Admin.Err != ""
	})

	// A workspace admin may re-embed; a plain member never reaches the Hub.
	wsAdmin := hubclient.UserProfile{
		ID: "u-ws-admin", Email: "ws-admin@example.invalid", SystemRole: "member",
		Memberships: []hubclient.Membership{{WorkspaceID: "ws-1", Role: "admin"}},
	}
	wsFake := &fakeAdmin{}
	wsApp := newAdminSectionsApp(t, wsFake, &fakeDelegations{}, wsAdmin)
	wsApp.RefreshAdmin()
	waitAdminHistory(t, wsApp)
	wsApp.RequestReembedMemories(50)
	wsApp.ConfirmAdmin()
	waitFor(t, "workspace admin reembed", func() bool {
		return wsFake.inspect().reembedCalls == 1
	})

	memberFake := &fakeAdmin{}
	memberApp := newAdminSectionsApp(t, memberFake, &fakeDelegations{}, memberProfile())
	memberApp.RefreshAdmin()
	waitFor(t, "member admin denied", func() bool { return memberApp.State().Admin.Err != "" })
	memberApp.RequestReembedMemories(50)
	memberApp.ConfirmAdmin()
	if memberFake.inspect().reembedCalls != 0 {
		t.Fatal("member reached ReembedMemories")
	}
}

func TestAdminMemorySearchModeIsStored(t *testing.T) {
	admin := &fakeAdmin{
		memorySearchResults:  []hubclient.ScoredMemory{{Memory: hubclient.Memory{ID: "m-1", Content: "runbook"}}},
		memorySearchMode:     hubclient.MemorySearchModeText,
		memorySearchDegraded: "query embedding unavailable: provider down",
	}
	a := newAdminSectionsApp(t, admin, &fakeDelegations{}, ownerProfile())
	a.RefreshAdmin()
	waitAdminHistory(t, a)

	a.SearchAdminMemories("runbook")
	waitFor(t, "memory search", func() bool {
		st := a.State().Admin
		return st.MemorySearchActive && !st.MemorySearchLoading
	})
	st := a.State().Admin
	if st.MemorySearchMode != hubclient.MemorySearchModeText ||
		st.MemorySearchDegraded != "query embedding unavailable: provider down" {
		t.Fatalf("search mode state = %q / %q", st.MemorySearchMode, st.MemorySearchDegraded)
	}

	a.ClearAdminMemorySearch()
	if st := a.State().Admin; st.MemorySearchMode != "" || st.MemorySearchDegraded != "" {
		t.Fatalf("clear kept search mode: %+v", st)
	}
}

func TestNormalizeAuditSourceAcceptsDurableSources(t *testing.T) {
	for _, source := range []string{
		hubclient.AuditSourceTask, hubclient.AuditSourceApproval,
		hubclient.AuditSourceNotification, hubclient.AuditSourceWorkspace,
		hubclient.AuditSourceMember, hubclient.AuditSourceDevice,
		hubclient.AuditSourceCatalog, hubclient.AuditSourceSecret,
		hubclient.AuditSourceMemory,
	} {
		if got := normalizeAuditSource("  " + source + "  "); got != source {
			t.Errorf("normalizeAuditSource(%q) = %q", source, got)
		}
	}
	if got := normalizeAuditSource("bogus"); got != hubclient.AuditSourceAll {
		t.Fatalf("normalizeAuditSource(bogus) = %q", got)
	}
}
