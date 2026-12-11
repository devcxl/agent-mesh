package app

import (
	"context"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

const defaultSessionPageSize int32 = 25

// SessionFilterNames are the filters the settings/session browser exposes, in
// display order.
var SessionFilterNames = []string{
	hubclient.SessionFilterAll,
	hubclient.SessionFilterActive,
	hubclient.SessionFilterWaiting,
	hubclient.SessionFilterQueued,
	hubclient.SessionFilterCompleted,
	hubclient.SessionFilterFailed,
}

func normalizeSessionFilter(filter string) string {
	filter = strings.ToLower(strings.TrimSpace(filter))
	if _, ok := hubclient.SessionStatusValue(filter); ok {
		return filter
	}
	return hubclient.SessionFilterAll
}

// RefreshSessionsAsync reloads the session browser page in the background.
func (a *App) RefreshSessionsAsync() {
	if a.sessionLister == nil {
		return
	}
	a.mu.Lock()
	if a.state.Offline {
		a.mu.Unlock()
		a.update(func(s *State) { s.Sessions.Err = i18n.T("sessions.notice.offline") })
		return
	}
	workspaceID := a.state.CurrentWorkspace
	if workspaceID == "" {
		a.mu.Unlock()
		return
	}
	filter := a.state.Sessions.Filter
	page := a.state.Sessions.Page
	pageSize := a.state.Sessions.PageSize
	if pageSize <= 0 {
		pageSize = defaultSessionPageSize
	}
	a.sessionsEpoch++
	epoch := a.sessionsEpoch
	a.state.Sessions.Loading = true
	a.state.Sessions.Err = ""
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		pageResult, err := a.sessionLister.ListSessions(ctx, workspaceID, hubclient.SessionFilter{
			Status: filter,
			Limit:  pageSize,
			Offset: int32(page) * pageSize,
		})
		a.mu.Lock()
		stale := a.sessionsEpoch != epoch || a.state.CurrentWorkspace != workspaceID
		a.mu.Unlock()
		if stale {
			return
		}
		if err != nil {
			a.update(func(s *State) {
				s.Sessions.Loading = false
				s.Sessions.Err = i18n.T("sessions.notice.loadFailed", hubclient.DescribeError(err))
			})
			a.logger.Warn("list sessions failed", "workspace", workspaceID, "err", err)
			return
		}
		a.update(func(s *State) {
			s.Sessions.Loading = false
			s.Sessions.Err = ""
			s.Sessions.Items = pageResult.Sessions
			s.Sessions.Total = pageResult.Total
			s.Sessions.Filter = filter
			s.Sessions.Page = page
			s.Sessions.PageSize = pageSize
			s.Sessions.Source = SourceLive
			s.Sessions.LoadedAt = a.now()
		})
	}()
}

// SetSessionsFilter resets to the first page and reloads.
func (a *App) SetSessionsFilter(filter string) {
	filter = normalizeSessionFilter(filter)
	a.mu.Lock()
	if a.state.Sessions.Filter == filter && a.state.Sessions.Page == 0 {
		a.mu.Unlock()
		a.RefreshSessionsAsync()
		return
	}
	a.state.Sessions.Filter = filter
	a.state.Sessions.Page = 0
	a.sessionsEpoch++
	a.mu.Unlock()
	a.publish()
	a.RefreshSessionsAsync()
}

// SessionsPrevPage moves one page toward newer sessions.
func (a *App) SessionsPrevPage() {
	a.mu.Lock()
	if a.state.Sessions.Page <= 0 {
		a.mu.Unlock()
		return
	}
	a.state.Sessions.Page--
	a.mu.Unlock()
	a.publish()
	a.RefreshSessionsAsync()
}

// SessionsNextPage moves one page toward older sessions when another exists.
func (a *App) SessionsNextPage() {
	a.mu.Lock()
	if !a.state.Sessions.HasNextPage() {
		a.mu.Unlock()
		return
	}
	a.state.Sessions.Page++
	a.mu.Unlock()
	a.publish()
	a.RefreshSessionsAsync()
}

// refreshSessionsForWorkspace loads the first page for a workspace switch.
func (a *App) refreshSessionsForWorkspace(ctx context.Context, workspaceID string, epoch uint64) {
	if a.sessionLister == nil || !a.workspaceIsCurrent(workspaceID, epoch) {
		return
	}
	a.mu.Lock()
	a.sessionsEpoch++
	sessionEpoch := a.sessionsEpoch
	a.state.Sessions.Loading = true
	a.mu.Unlock()
	pageResult, err := a.sessionLister.ListSessions(ctx, workspaceID, hubclient.SessionFilter{
		Status: hubclient.SessionFilterAll,
		Limit:  defaultSessionPageSize,
	})
	if !a.workspaceIsCurrent(workspaceID, epoch) {
		return
	}
	a.mu.Lock()
	stale := a.sessionsEpoch != sessionEpoch
	a.mu.Unlock()
	if stale {
		return
	}
	if err != nil {
		// Board/approval failures already surface offline state; a session
		// list failure is recorded in its own panel without a duplicate banner.
		a.update(func(s *State) {
			s.Sessions.Loading = false
			s.Sessions.Err = i18n.T("sessions.notice.loadFailed", hubclient.DescribeError(err))
		})
		return
	}
	a.update(func(s *State) {
		s.Sessions.Loading = false
		s.Sessions.Err = ""
		s.Sessions.Items = pageResult.Sessions
		s.Sessions.Total = pageResult.Total
		s.Sessions.Filter = hubclient.SessionFilterAll
		s.Sessions.Page = 0
		s.Sessions.PageSize = defaultSessionPageSize
		s.Sessions.Source = SourceLive
		s.Sessions.LoadedAt = a.now()
	})
}
