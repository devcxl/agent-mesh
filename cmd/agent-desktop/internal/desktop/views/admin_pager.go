package views

import (
	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// Page sizes mirror the app layer's request sizes so the pager's math matches
// the offsets the Hub returns.
const (
	adminUsagePageSize         = 20
	adminUsageSnapshotPageSize = 20
	adminMemoryPageSize        = 20
	adminDelegationPageSize    = 20
	adminAuditPageSize         = 20
	adminNotificationPageSize  = 20
)

func adminPageNumbers(offset int32, total int64, size int) (page, pages int) {
	if size <= 0 {
		size = 1
	}
	pages = int((total + int64(size) - 1) / int64(size))
	if pages < 1 {
		pages = 1
	}
	page = int(offset)/size + 1
	if page > pages {
		page = pages
	}
	if page < 1 {
		page = 1
	}
	return page, pages
}

// adminPager renders a range label and previous/next buttons. It is the only
// pagination control the Phase B sections use, so offsets stay consistent.
func (s *Shell) adminPager(c *ui.Context, prefix string, offset int32, total int64, size int, move func(delta int)) {
	page, pages := adminPageNumbers(offset, total, size)
	shown := 0
	if total > 0 {
		shown = size
		if remaining := int(total) - int(offset); remaining < shown {
			shown = remaining
		}
		if shown < 0 {
			shown = 0
		}
	}
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, i18n.T(prefix+".range", shown, total)).FontSize(9).TextColor(c.Theme().TextMuted)
		ui.Button(c, "←").OnClick(func() {
			if page > 1 {
				move(-1)
			}
		}).Label(i18n.T(prefix + ".prev")).AccessDisabled(page <= 1)
		ui.Text(c, i18n.T(prefix+".page", page, pages)).FontSize(9).TextColor(c.Theme().TextMuted)
		ui.Button(c, "→").OnClick(func() {
			if page < pages {
				move(1)
			}
		}).Label(i18n.T(prefix + ".next")).AccessDisabled(page >= pages)
	})
}
