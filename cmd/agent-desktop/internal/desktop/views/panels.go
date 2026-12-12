package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func emptyPanel(c *ui.Context, msg string) {
	t := c.Theme()
	ui.Box(c).Padding(16).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Text(c, msg).FontSize(12).TextColor(t.TextMuted).Wrap()
	})
}

func sourceLabel(source app.Source) string {
	switch source {
	case app.SourceLive:
		return i18n.T("common.source.live")
	case app.SourceCache:
		return i18n.T("common.source.cache")
	default:
		return i18n.T("common.source.none")
	}
}

func approvalStatusLabel(s string) string {
	s = strings.TrimPrefix(s, "APPROVAL_STATUS_")
	switch s {
	case "":
		return i18n.T("approval.status.unknown")
	case "PENDING":
		return i18n.T("approval.status.pending")
	case "APPROVED":
		return i18n.T("approval.status.approved")
	case "MODIFIED_APPROVED":
		return i18n.T("approval.status.modifiedApproved")
	case "REJECTED":
		return i18n.T("approval.status.rejected")
	case "EXPIRED":
		return i18n.T("approval.status.expired")
	case "CANCELLED":
		return i18n.T("approval.status.cancelled")
	default:
		return s
	}
}

func sessionStatusLabel(s string) string {
	s = strings.TrimPrefix(s, "SESSION_STATUS_")
	switch s {
	case "":
		return i18n.T("common.unknown")
	case "QUEUED":
		return i18n.T("session.status.queued")
	case "ACTIVE":
		return i18n.T("session.status.running")
	case "WAITING_APPROVAL":
		return i18n.T("session.status.waitingApproval")
	case "WAITING_INPUT":
		return i18n.T("session.status.waitingInput")
	case "PAUSED":
		return i18n.T("session.status.paused")
	case "COMPLETED":
		return i18n.T("session.status.completed")
	case "FAILED":
		return i18n.T("session.status.failed")
	case "ABORTED":
		return i18n.T("session.status.aborted")
	case "ARCHIVED":
		return i18n.T("session.status.archived")
	default:
		return s
	}
}
