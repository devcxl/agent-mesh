package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeDelegations struct {
	mu sync.Mutex

	page      hubclient.DelegationPage
	err       error
	detail    hubclient.DelegationDetail
	detailErr error

	listCalls    int
	lastListIn   hubclient.ListDelegationsInput
	detailCalls  int
	lastDetailWS string
	lastDetailID string
}

func (f *fakeDelegations) ListDelegations(_ context.Context, in hubclient.ListDelegationsInput) (hubclient.DelegationPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	f.lastListIn = in
	if f.err != nil {
		return hubclient.DelegationPage{}, f.err
	}
	return f.page, nil
}

func (f *fakeDelegations) GetDelegation(_ context.Context, workspaceID, delegationID string) (hubclient.DelegationDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detailCalls++
	f.lastDetailWS = workspaceID
	f.lastDetailID = delegationID
	if f.detailErr != nil {
		return hubclient.DelegationDetail{}, f.detailErr
	}
	return f.detail, nil
}

func (f *fakeDelegations) inspect() (calls int, in hubclient.ListDelegationsInput, detailID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls, f.lastListIn, f.lastDetailID
}

func newAdminSectionsApp(t *testing.T, admin *fakeAdmin, delegations *fakeDelegations, profile hubclient.UserProfile) *App {
	t.Helper()
	a := New(Options{
		Auth:        &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:       &fakeBoard{},
		Account:     &fakeAccount{profile: profile},
		Admin:       admin,
		Delegations: delegations,
		Now:         func() time.Time { return time.Unix(1000, 0) },
	})
	if err := a.Login(context.Background(), "owner@example.invalid", "pw"); err != nil {
		t.Fatalf("Login: %v", err)
	}
	return a
}

func waitAdminSections(t *testing.T, a *App) {
	t.Helper()
	waitFor(t, "phase B loaded", func() bool {
		st := a.State()
		return !st.Admin.UsageSummaryLoading && !st.Admin.UsageRecordsLoading &&
			!st.Admin.MemoryLoading && !st.Admin.DelegationsLoading
	})
}

func TestAdminPhaseBFiltersAndPagination(t *testing.T) {
	admin := &fakeAdmin{
		usageSummary: hubclient.UsageSummary{TotalSpentUSD: "2.500000", BudgetUSD: "10.000000"},
		usageRecords: []hubclient.UsageRecord{{Kind: hubclient.UsageKindMessage, Message: &hubclient.MessageUsageRecord{ID: "msg-1"}}},
		usageTotal:   45,
		memories:     []hubclient.Memory{{ID: "m-1", Content: "runbook"}},
		memoryTotal:  45,
	}
	delegations := &fakeDelegations{page: hubclient.DelegationPage{
		Delegations: []hubclient.Delegation{{ID: "del-1", Status: "completed"}},
		Total:       45,
	}}
	a := newAdminSectionsApp(t, admin, delegations, ownerProfile())

	a.RefreshAdmin()
	waitAdminSections(t, a)
	view := admin.inspect()
	if view.lastUsageSummaryInput.GroupBy != hubclient.UsageGroupModel {
		t.Fatalf("default group = %q, want model", view.lastUsageSummaryInput.GroupBy)
	}
	if view.lastUsageRecordsInput.Limit != adminUsageRecordsPageSize {
		t.Fatalf("usage limit = %d", view.lastUsageRecordsInput.Limit)
	}
	if view.lastMemoryInput.WorkspaceID != "ws-1" || view.lastMemoryInput.Scope != hubclient.MemoryScopeWorkspace {
		t.Fatalf("memory input = %+v", view.lastMemoryInput)
	}
	_, listIn, _ := delegations.inspect()
	if listIn.WorkspaceID != "ws-1" || listIn.Limit != adminDelegationPageSize {
		t.Fatalf("delegation input = %+v", listIn)
	}

	a.SetAdminUsageGroup(hubclient.UsageGroupDay)
	waitFor(t, "group day", func() bool {
		return admin.inspect().lastUsageSummaryInput.GroupBy == hubclient.UsageGroupDay
	})

	a.SetAdminUsageKind(hubclient.UsageKindMessage)
	waitFor(t, "kind message", func() bool {
		return admin.inspect().lastUsageRecordsInput.Kind == hubclient.UsageKindMessage
	})

	a.SetAdminUsagePeriod("2026-01-01", "2026-01-02")
	waitFor(t, "period applied", func() bool {
		in := admin.inspect().lastUsageSummaryInput
		return in.PeriodStart.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	})
	in := admin.inspect().lastUsageSummaryInput
	if !in.PeriodEnd.Equal(time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("period end = %v, want exclusive 2026-01-03", in.PeriodEnd)
	}

	a.SetAdminUsagePage(1)
	waitFor(t, "usage page 2", func() bool {
		return admin.inspect().lastUsageRecordsInput.Offset == adminUsageRecordsPageSize
	})
	a.SetAdminUsagePage(10)
	waitFor(t, "usage page clamp", func() bool {
		return admin.inspect().lastUsageRecordsInput.Offset == 40
	})

	a.SetAdminMemoryScope(hubclient.MemoryScopeGlobal)
	waitFor(t, "global scope", func() bool {
		in := admin.inspect().lastMemoryInput
		return in.Scope == hubclient.MemoryScopeGlobal && in.WorkspaceID == ""
	})

	a.SetAdminMemoryFilter(hubclient.MemoryTypeFact, hubclient.MemoryTrustVerified, true)
	waitFor(t, "memory filters", func() bool {
		in := admin.inspect().lastMemoryInput
		return in.MemoryType == hubclient.MemoryTypeFact && in.TrustLevel == hubclient.MemoryTrustVerified &&
			in.IncludeSuperseded
	})

	a.SetAdminDelegationFilter(hubclient.DelegationStatusCompleted, "parent-1", "agent-1", "2026-02-01", "")
	waitFor(t, "delegation filters", func() bool {
		_, in, _ := delegations.inspect()
		return len(in.Statuses) == 1 && in.Statuses[0] == hubclient.DelegationStatusCompleted &&
			in.ParentSessionID == "parent-1" && in.TargetAgentID == "agent-1" &&
			in.From.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	})

	a.SetAdminMemoryPage(1)
	waitFor(t, "memory page 2", func() bool {
		return admin.inspect().lastMemoryInput.Offset == adminMemoryPageSize
	})
	a.SetAdminDelegationPage(1)
	waitFor(t, "delegation page 2", func() bool {
		_, in, _ := delegations.inspect()
		return in.Offset == adminDelegationPageSize
	})
}

func TestAdminMemoryMutationsRespectScopeRBAC(t *testing.T) {
	admin := &fakeAdmin{}
	delegations := &fakeDelegations{}
	a := newAdminSectionsApp(t, admin, delegations, ownerProfile())
	a.RefreshAdmin()
	waitAdminSections(t, a)

	a.VerifyMemory("m-workspace", hubclient.MemoryTrustVerified, false)
	waitFor(t, "workspace verify", func() bool { return admin.inspect().memoryVerifyCalls == 1 })
	view := admin.inspect()
	if view.memoryVerifyWS != "ws-1" || view.memoryVerifyID != "m-workspace" ||
		view.memoryVerifyTrust != hubclient.MemoryTrustVerified {
		t.Fatalf("verify = %+v", view)
	}

	a.VerifyMemory("m-global", hubclient.MemoryTrustUnverified, true)
	waitFor(t, "global verify", func() bool { return admin.inspect().memoryVerifyCalls == 2 })
	if ws := admin.inspect().memoryVerifyWS; ws != "" {
		t.Fatalf("global verify workspace = %q, want empty system scope", ws)
	}

	a.RequestDeleteMemory("m-workspace", false)
	if confirm := a.State().Admin.Confirm; confirm == nil || confirm.Kind != AdminConfirmDeleteMemory || confirm.MemoryGlobal {
		t.Fatalf("confirm = %+v", confirm)
	}
	a.ConfirmAdmin()
	waitFor(t, "workspace delete", func() bool { return admin.inspect().memoryDeleteCalls == 1 })

	// A workspace admin (no system role) may manage workspace memory but the
	// app refuses to send a global mutation with an empty scope.
	workspaceAdmin := hubclient.UserProfile{
		ID: "u-ws-admin", Email: "ws-admin@example.invalid", SystemRole: "member",
		Memberships: []hubclient.Membership{{WorkspaceID: "ws-1", Role: "admin"}},
	}
	admin2 := &fakeAdmin{}
	wsApp := newAdminSectionsApp(t, admin2, &fakeDelegations{}, workspaceAdmin)
	wsApp.RefreshAdmin()
	waitAdminSections(t, wsApp)
	wsApp.SetAdminMemoryScope(hubclient.MemoryScopeGlobal)
	waitFor(t, "workspace admin falls back to workspace scope", func() bool {
		return admin2.inspect().lastMemoryInput.Scope == hubclient.MemoryScopeWorkspace
	})
	wsApp.VerifyMemory("m-global", hubclient.MemoryTrustVerified, true)
	if admin2.inspect().memoryVerifyCalls != 0 {
		t.Fatal("workspace admin sent a global verify")
	}
	if wsApp.State().Admin.Err == "" {
		t.Fatal("global denial not surfaced")
	}
}

func TestAdminPhaseBMemberReadOnly(t *testing.T) {
	admin := &fakeAdmin{}
	delegations := &fakeDelegations{}
	a := newAdminSectionsApp(t, admin, delegations, memberProfile())

	a.RefreshAdmin()
	waitFor(t, "member denied", func() bool { return a.State().Admin.Err != "" })
	view := admin.inspect()
	if view.usageSummaryCalls+view.usageRecordsCalls+view.memoryCalls != 0 {
		t.Fatalf("phase B reads ran for a member: %+v", view)
	}
	if calls, _, _ := delegations.inspect(); calls != 0 {
		t.Fatalf("delegation reads ran for a member: %d", calls)
	}

	a.VerifyMemory("m-1", hubclient.MemoryTrustVerified, false)
	a.DeleteMemory("m-1", false)
	view = admin.inspect()
	if view.memoryVerifyCalls+view.memoryDeleteCalls != 0 {
		t.Fatal("member memory mutations reached the Hub")
	}
}

func TestSelectDelegationLoadsDetail(t *testing.T) {
	admin := &fakeAdmin{}
	delegations := &fakeDelegations{detail: hubclient.DelegationDetail{
		Delegation: hubclient.Delegation{ID: "del-1", Status: "completed"},
		Timeline:   []hubclient.DelegationTimelineEntry{{Event: "created"}},
	}}
	a := newAdminSectionsApp(t, admin, delegations, ownerProfile())
	a.RefreshAdmin()
	waitAdminSections(t, a)

	a.SelectDelegation("del-1")
	waitFor(t, "delegation detail", func() bool {
		st := a.State().Admin
		return st.DelegationDetail != nil && !st.DelegationDetailLoading
	})
	_, _, id := delegations.inspect()
	if id != "del-1" {
		t.Fatalf("detail id = %q", id)
	}
	if detail := a.State().Admin.DelegationDetail; detail == nil || detail.Delegation.ID != "del-1" {
		t.Fatalf("detail = %+v", detail)
	}

	a.CloseDelegationDetail()
	if a.State().Admin.DelegationDetail != nil || a.State().Admin.DelegationDetailID != "" {
		t.Fatal("detail drawer was not closed")
	}
}
