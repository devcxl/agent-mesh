package app

import (
	"errors"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func waitAdminAudit(t *testing.T, a *App) {
	t.Helper()
	waitFor(t, "audit loaded", func() bool {
		return !a.State().Admin.AuditLoading
	})
}

func TestAdminAuditFiltersAndPagination(t *testing.T) {
	admin := &fakeAdmin{
		auditEvents: []hubclient.AuditEvent{{
			ID: "evt-1", Source: hubclient.AuditSourceTask, EventType: "moved",
			Summary: `moved from "Todo" to "Doing"`, CreatedAt: time.Unix(1000, 0),
		}},
		auditTotal: 45,
	}
	delegations := &fakeDelegations{}
	a := newAdminSectionsApp(t, admin, delegations, ownerProfile())

	a.RefreshAdmin()
	waitAdminAudit(t, a)
	view := admin.inspect()
	if view.lastAuditInput.WorkspaceID != "ws-1" || view.lastAuditInput.Limit != adminAuditPageSize ||
		view.lastAuditInput.Offset != 0 || len(view.lastAuditInput.Sources) != 0 {
		t.Fatalf("default audit input = %+v", view.lastAuditInput)
	}
	if st := a.State().Admin; len(st.AuditEvents) != 1 || st.AuditTotal != 45 {
		t.Fatalf("audit state = events %d total %d", len(st.AuditEvents), st.AuditTotal)
	}

	a.SetAdminAuditFilter("task", "moved", "u-1", "d-1", "2026-01-01", "2026-01-02")
	waitFor(t, "audit filtered", func() bool {
		in := admin.inspect().lastAuditInput
		return len(in.Sources) == 1 && in.Sources[0] == hubclient.AuditSourceTask &&
			len(in.EventTypes) == 1 && in.EventTypes[0] == "moved"
	})
	in := admin.inspect().lastAuditInput
	if in.ActorUserID != "u-1" || in.ActorDeviceID != "d-1" {
		t.Fatalf("audit actors = %q/%q", in.ActorUserID, in.ActorDeviceID)
	}
	if want := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC); !in.From.Equal(want) {
		t.Fatalf("from = %v, want %v", in.From, want)
	}
	if want := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC); !in.To.Equal(want) {
		t.Fatalf("to = %v, want %v", in.To, want)
	}
	if in.Offset != 0 {
		t.Fatalf("filter offset = %d, want 0", in.Offset)
	}

	// Capture the call baseline before each trigger: the refresh runs on its
	// own goroutine, so on a multi-core runner it can finish before the test
	// reads the count, and a post-trigger baseline would wait for a call that
	// already happened.
	calls := admin.inspect().auditCalls
	a.SetAdminAuditPage(1)
	waitFor(t, "audit next page", func() bool {
		in := admin.inspect()
		return in.auditCalls > calls && in.lastAuditInput.Offset == adminAuditPageSize
	})
	calls = admin.inspect().auditCalls
	a.SetAdminAuditPage(-1)
	waitFor(t, "audit previous page", func() bool {
		in := admin.inspect()
		return in.auditCalls > calls && in.lastAuditInput.Offset == 0
	})

	calls = admin.inspect().auditCalls
	a.ResetAdminAuditFilters()
	waitFor(t, "audit reset", func() bool {
		in := admin.inspect()
		return in.auditCalls > calls && len(in.lastAuditInput.Sources) == 0 &&
			len(in.lastAuditInput.EventTypes) == 0 &&
			in.lastAuditInput.ActorUserID == "" && in.lastAuditInput.ActorDeviceID == "" &&
			in.lastAuditInput.Offset == 0 && !a.State().Admin.AuditLoading
	})
	st := a.State().Admin
	if st.AuditSource != hubclient.AuditSourceAll || st.AuditEventType != "" ||
		st.AuditFrom != "" || st.AuditTo != "" {
		t.Fatalf("reset filters = %+v", st)
	}
}

func TestAdminAuditLoadError(t *testing.T) {
	admin := &fakeAdmin{auditErr: errors.New("boom")}
	a := newAdminSectionsApp(t, admin, &fakeDelegations{}, ownerProfile())

	a.RefreshAdmin()
	waitFor(t, "audit error", func() bool {
		st := a.State().Admin
		return !st.AuditLoading && st.AuditErr != ""
	})
	if a.State().Admin.AuditErr == "" {
		t.Fatal("audit error missing")
	}
}

func TestAdminAuditRejectsStaleWorkspace(t *testing.T) {
	admin := &fakeAdmin{
		auditEvents: []hubclient.AuditEvent{{ID: "evt-1", Source: hubclient.AuditSourceTask}},
		auditTotal:  1,
	}
	a := newAdminSectionsApp(t, admin, &fakeDelegations{}, ownerProfile())

	a.RefreshAdmin()
	waitAdminAudit(t, a)

	// A response arriving for the old workspace must not overwrite the new
	// state. updateAdmin is the shared guard, exercised directly here.
	a.mu.Lock()
	epoch := a.adminEpoch
	a.mu.Unlock()
	if a.updateAdmin("ws-other", epoch, func(s *State) {
		s.Admin.AuditEvents = nil
	}) {
		t.Fatal("stale audit response applied")
	}
	if len(a.State().Admin.AuditEvents) != 1 {
		t.Fatalf("audit events cleared by stale response: %+v", a.State().Admin.AuditEvents)
	}
}
