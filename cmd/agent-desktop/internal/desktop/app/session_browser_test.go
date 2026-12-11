package app

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

type fakeSessions struct {
	mu    sync.Mutex
	reqs  []hubclient.SessionFilter
	pages map[string]hubclient.SessionPage
	err   error
}

func (f *fakeSessions) ListSessions(_ context.Context, workspaceID string, filter hubclient.SessionFilter) (hubclient.SessionPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, filter)
	if f.err != nil {
		return hubclient.SessionPage{}, f.err
	}
	if page, ok := f.pages[workspaceID]; ok {
		return page, nil
	}
	return hubclient.SessionPage{}, nil
}

func (f *fakeSessions) lastRequest(t *testing.T) hubclient.SessionFilter {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("no ListSessions request recorded")
	}
	return f.reqs[len(f.reqs)-1]
}

func waitForState(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func newSessionsTestApp(api SessionsAPI) *App {
	a := New(Options{Sessions: api, Now: func() time.Time { return time.Unix(1000, 0) }})
	a.mu.Lock()
	a.state.CurrentWorkspace = "ws-1"
	a.mu.Unlock()
	return a
}

func TestSessionsFilterAndPagination(t *testing.T) {
	api := &fakeSessions{pages: map[string]hubclient.SessionPage{
		"ws-1": {
			Total: 60,
			Sessions: []hubclient.SessionSummary{
				{ID: "s1", Status: "ACTIVE", Title: "One"},
				{ID: "s2", Status: "WAITING_APPROVAL", Title: "Two"},
			},
		},
	}}
	a := newSessionsTestApp(api)
	a.RefreshSessionsAsync()
	waitForState(t, "initial session page", func() bool {
		st := a.State().Sessions
		return !st.Loading && len(st.Items) == 2
	})
	st := a.State().Sessions
	if st.Total != 60 || st.Filter != hubclient.SessionFilterAll || st.Source != SourceLive {
		t.Fatalf("state = %+v", st)
	}
	if len(st.Live()) != 2 {
		t.Fatalf("live rail sessions = %d, want 2", len(st.Live()))
	}
	first := api.lastRequest(t)
	if first.Offset != 0 || first.Limit != defaultSessionPageSize || first.Status != hubclient.SessionFilterAll {
		t.Fatalf("first request = %+v", first)
	}

	a.SetSessionsFilter(hubclient.SessionFilterWaiting)
	waitForState(t, "filtered page", func() bool {
		return a.State().Sessions.Filter == hubclient.SessionFilterWaiting && !a.State().Sessions.Loading
	})
	filtered := api.lastRequest(t)
	if filtered.Status != hubclient.SessionFilterWaiting || filtered.Offset != 0 {
		t.Fatalf("filtered request = %+v", filtered)
	}

	a.SessionsNextPage()
	waitForState(t, "second page", func() bool {
		return a.State().Sessions.Page == 1 && !a.State().Sessions.Loading
	})
	next := api.lastRequest(t)
	if next.Offset != defaultSessionPageSize {
		t.Fatalf("next offset = %d, want %d", next.Offset, defaultSessionPageSize)
	}

	a.SessionsPrevPage()
	waitForState(t, "first page again", func() bool {
		return a.State().Sessions.Page == 0 && !a.State().Sessions.Loading
	})
	prev := api.lastRequest(t)
	if prev.Offset != 0 {
		t.Fatalf("prev offset = %d", prev.Offset)
	}
}

func TestSessionsRefreshErrorIsReported(t *testing.T) {
	api := &fakeSessions{err: fmt.Errorf("dial failed")}
	a := newSessionsTestApp(api)
	a.RefreshSessionsAsync()
	waitForState(t, "session error", func() bool {
		return !a.State().Sessions.Loading && a.State().Sessions.Err != ""
	})
	if got := a.State().Sessions.Err; got == "" {
		t.Fatal("empty error")
	}
}

func TestSessionsUnknownFilterFallsBackToAll(t *testing.T) {
	api := &fakeSessions{}
	a := newSessionsTestApp(api)
	a.SetSessionsFilter("bogus")
	waitForState(t, "fallback filter", func() bool {
		return !a.State().Sessions.Loading
	})
	if got := api.lastRequest(t).Status; got != hubclient.SessionFilterAll {
		t.Fatalf("status = %q, want all", got)
	}
}

func TestPreferencesActions(t *testing.T) {
	a := New(Options{})
	if st := a.State(); st.Theme != "system" || st.LocalePreference != "system" {
		t.Fatalf("defaults = theme %q locale %q", st.Theme, st.LocalePreference)
	}
	a.SetTheme("dark")
	if got := a.State().Theme; got != "dark" {
		t.Fatalf("theme = %q", got)
	}
	a.SetTheme("nonsense")
	if got := a.State().Theme; got != "system" {
		t.Fatalf("normalized theme = %q", got)
	}
	if err := i18n.SetLocale(i18n.En); err != nil {
		t.Fatal(err)
	}
	a.SetNotifications(false)
	if a.State().NotificationsEnabled {
		t.Fatal("notifications still enabled")
	}
	if err := a.SetLocalePreference(i18n.ZhCN); err != nil {
		t.Fatal(err)
	}
	if st := a.State(); st.Locale != i18n.ZhCN || st.LocalePreference != i18n.ZhCN {
		t.Fatalf("locale state = %+v", st)
	}
	if err := i18n.SetLocale(i18n.En); err != nil {
		t.Fatal(err)
	}
}
