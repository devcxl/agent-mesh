package app

import (
	"context"
	"strings"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// Phase B3 audit feed (issue #123). The feed is read-only: rows are projected
// from task events and tool approvals by the Hub, and approvals never expose
// arguments or decision notes. Filters stay in AdminState so a refresh or
// section switch reuses them, exactly like the other Phase B surfaces.

const adminAuditPageSize = 20

// refreshAdminAudit loads the audit page with the last submitted filters.
func (a *App) refreshAdminAudit(ctx context.Context, api AdminAPI, workspaceID string, epoch uint64) {
	a.mu.Lock()
	in := hubclient.ListAuditEventsInput{
		WorkspaceID:   workspaceID,
		ActorUserID:   a.state.Admin.AuditActorUserID,
		ActorDeviceID: a.state.Admin.AuditActorDeviceID,
		From:          adminParseDate(a.state.Admin.AuditFrom),
		To:            adminParseDateEnd(a.state.Admin.AuditTo),
		Limit:         adminAuditPageSize,
		Offset:        a.state.Admin.AuditOffset,
	}
	if eventType := strings.TrimSpace(a.state.Admin.AuditEventType); eventType != "" {
		in.EventTypes = []string{eventType}
	}
	if source := a.state.Admin.AuditSource; source != "" && source != hubclient.AuditSourceAll {
		in.Sources = []string{source}
	}
	a.mu.Unlock()

	if api == nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.AuditLoading = false
			s.Admin.AuditErr = i18n.T("admin.error.service")
		})
		return
	}
	page, err := api.ListAuditEvents(ctx, in)
	if err != nil {
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.AuditLoading = false
			s.Admin.AuditErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
		})
		return
	}
	a.updateAdmin(workspaceID, epoch, func(s *State) {
		s.Admin.AuditEvents = page.Events
		s.Admin.AuditTotal = page.Total
		s.Admin.AuditLoading = false
		s.Admin.AuditErr = ""
	})
}

// SetAdminAuditFilter applies the source/type/actor/date filters and reloads
// from the first page. Unsupported source values fall back to "all" rather
// than sending an enum the Hub would reject.
func (a *App) SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to string) {
	a.update(func(s *State) {
		s.Admin.AuditSource = normalizeAuditSource(source)
		s.Admin.AuditEventType = strings.TrimSpace(eventType)
		s.Admin.AuditActorUserID = strings.TrimSpace(actorUserID)
		s.Admin.AuditActorDeviceID = strings.TrimSpace(actorDeviceID)
		s.Admin.AuditFrom = strings.TrimSpace(from)
		s.Admin.AuditTo = strings.TrimSpace(to)
		s.Admin.AuditOffset = 0
	})
	a.RefreshAdmin()
}

// ResetAdminAuditFilters returns the audit feed to both sources and no
// filters, then reloads.
func (a *App) ResetAdminAuditFilters() {
	a.update(func(s *State) {
		s.Admin.AuditSource = hubclient.AuditSourceAll
		s.Admin.AuditEventType = ""
		s.Admin.AuditActorUserID = ""
		s.Admin.AuditActorDeviceID = ""
		s.Admin.AuditFrom = ""
		s.Admin.AuditTo = ""
		s.Admin.AuditOffset = 0
	})
	a.RefreshAdmin()
}

// SetAdminAuditPage moves the audit feed by delta pages.
func (a *App) SetAdminAuditPage(delta int) {
	a.mu.Lock()
	offset := int(a.state.Admin.AuditOffset) + delta*adminAuditPageSize
	total := int(a.state.Admin.AuditTotal)
	if offset < 0 {
		offset = 0
	}
	if offset > total && total > 0 {
		offset = ((total - 1) / adminAuditPageSize) * adminAuditPageSize
	}
	a.mu.Unlock()
	a.update(func(s *State) { s.Admin.AuditOffset = int32(offset) })
	a.RefreshAdmin()
}

func normalizeAuditSource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case hubclient.AuditSourceTask:
		return hubclient.AuditSourceTask
	case hubclient.AuditSourceApproval:
		return hubclient.AuditSourceApproval
	case hubclient.AuditSourceNotification:
		return hubclient.AuditSourceNotification
	case hubclient.AuditSourceWorkspace:
		return hubclient.AuditSourceWorkspace
	case hubclient.AuditSourceMember:
		return hubclient.AuditSourceMember
	case hubclient.AuditSourceDevice:
		return hubclient.AuditSourceDevice
	case hubclient.AuditSourceCatalog:
		return hubclient.AuditSourceCatalog
	case hubclient.AuditSourceSecret:
		return hubclient.AuditSourceSecret
	case hubclient.AuditSourceMemory:
		return hubclient.AuditSourceMemory
	default:
		return hubclient.AuditSourceAll
	}
}
