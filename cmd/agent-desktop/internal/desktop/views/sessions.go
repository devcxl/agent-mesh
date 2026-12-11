package views

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func (s *Shell) sessionsListState() *ui.ListState {
	if s.sessionsList == nil {
		s.sessionsList = &ui.ListState{}
	}
	return s.sessionsList
}

// sessionsView is the session browser. The list is always present; selecting a
// session opens the existing transcript panel beside it.
func (s *Shell) sessionsView(c *ui.Context, st app.State) {
	if st.CurrentWorkspace == "" {
		emptyPanel(c, i18n.T("sessions.emptyWorkspace"))
		return
	}
	t := c.Theme()
	ui.Row(c).Grow(1).FillHeight().Gap(14).Children(func() {
		s.sessionListPane(c, st, 380)
		ui.Column(c).Grow(1).FillHeight().BorderWidth(0, 0, 0, 1).
			BorderColor(t.Border).PaddingLeft(14).Children(func() {
			if st.Session.SessionID == "" {
				emptyPanel(c, i18n.T("sessions.selectPrompt"))
				return
			}
			s.sessionView(c, st)
		})
	})
}

// sessionListPane renders the filterable, paginated session list. width 0
// fills the content area when no transcript is open.
func (s *Shell) sessionListPane(c *ui.Context, st app.State, width float32) {
	t := c.Theme()
	sessions := st.Sessions
	pane := ui.Column(c).FillHeight().Gap(8)
	if width > 0 {
		pane.Width(width)
	} else {
		pane.Grow(1)
	}
	pane.Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("sessions.history")).FontSize(13).Bold()
			ui.Text(c, i18n.T("sessions.total", i18n.FormatNumber(sessions.Total))).
				FontSize(10).TextColor(t.TextMuted)
			ui.Box(c).Grow(1)
			if sessions.Loading {
				ui.Spinner(c)
			}
			ui.Button(c, i18n.T("sessions.refresh")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshSessions()
				}
			})
		})
		s.sessionFilters(c, sessions)
		if sessions.Err != "" {
			ui.Text(c, sessions.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if len(sessions.Items) == 0 {
			if sessions.Loading {
				ui.Text(c, i18n.T("sessions.loading")).FontSize(11).TextColor(t.TextMuted)
			} else if sessions.Filter != "" && sessions.Filter != hubclient.SessionFilterAll {
				emptyPanel(c, i18n.T("sessions.emptyFiltered"))
			} else {
				emptyPanel(c, i18n.T("sessions.empty"))
			}
		} else {
			s.sessionRows(c, st, sessions)
		}
		if sessions.HasPrevPage() || sessions.HasNextPage() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Button(c, i18n.T("sessions.prev")).Disabled(!sessions.HasPrevPage()).OnClick(func() {
					if s.Actions != nil {
						s.Actions.SessionsPrevPage()
					}
				})
				ui.Text(c, i18n.T("sessions.page", sessions.Page+1, sessions.PageCount())).
					FontSize(10).TextColor(t.TextMuted)
				ui.Box(c).Grow(1)
				ui.Button(c, i18n.T("sessions.next")).Disabled(!sessions.HasNextPage()).OnClick(func() {
					if s.Actions != nil {
						s.Actions.SessionsNextPage()
					}
				})
			})
		}
	})
}

func (s *Shell) sessionFilters(c *ui.Context, sessions app.SessionsState) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(4).Wrap().Children(func() {
		for _, filter := range app.SessionFilterNames {
			filter := filter
			selected := sessions.Filter == filter || (sessions.Filter == "" && filter == hubclient.SessionFilterAll)
			chip := ui.Box(c).Key("session-filter-"+filter).Padding(2, 8).Radius(999).
				Background(t.SurfaceHover).Border(1, t.Border).OnClick(func() {
				if s.Actions != nil {
					s.Actions.SetSessionFilter(filter)
				}
			}).Role(ui.RoleButton).Label(sessionFilterLabel(filter))
			if selected {
				chip.Background(t.Accent).Border(1, t.Accent)
			}
			chip.Children(func() {
				color := t.TextMuted
				if selected {
					color = t.AccentText
				}
				ui.Text(c, sessionFilterLabel(filter)).FontSize(10).TextColor(color)
			})
		}
	})
}

func (s *Shell) sessionRows(c *ui.Context, st app.State, sessions app.SessionsState) {
	t := c.Theme()
	items := sessions.Items
	list := s.sessionsListState()
	list.Key = func(i int) any {
		if i >= 0 && i < len(items) {
			return items[i].ID
		}
		return i
	}
	now := time.Now()
	ui.List(c, list, len(items), func(i int) {
		item := items[i]
		selected := item.ID == st.Session.SessionID
		row := ui.Box(c).Key("session-"+item.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border)
		if selected {
			row.Border(2, t.Accent).Background(t.SurfaceHover)
		}
		row.OnClick(func() {
			if s.Actions != nil {
				s.Actions.OpenSession(item.ID)
			}
		})
		row.Children(func() {
			ui.Column(c).Gap(3).Children(func() {
				ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Children(func() {
					s.statusDot(c, sessionStatusColor(item.Status, t))
					ui.Text(c, sessionTitle(item)).FontSize(11).Bold().Grow(1).SingleLine()
					if !item.UpdatedAt.IsZero() {
						ui.Text(c, i18n.FormatRelative(item.UpdatedAt, now)).FontSize(9).TextColor(t.TextMuted)
					}
				})
				ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
					ui.Badge(c, sessionStatusLabel(item.Status)).FontSize(9)
					if item.DeviceID != "" {
						ui.Text(c, i18n.T("sessions.device", shortID(item.DeviceID))).FontSize(9).TextColor(t.TextMuted)
					}
					if item.MessageCount > 0 {
						ui.Text(c, i18n.T("sessions.messages", i18n.FormatNumber(int64(item.MessageCount)))).FontSize(9).TextColor(t.TextMuted)
					}
					if label := sessionBudget(item); label != "" {
						ui.Text(c, label).FontSize(9).TextColor(t.TextMuted)
					}
				})
			})
		})
	}).Grow(1).FillWidth().Padding(2)
}

func sessionFilterLabel(filter string) string {
	switch filter {
	case hubclient.SessionFilterActive:
		return i18n.T("sessions.filter.active")
	case hubclient.SessionFilterWaiting:
		return i18n.T("sessions.filter.waiting")
	case hubclient.SessionFilterQueued:
		return i18n.T("sessions.filter.queued")
	case hubclient.SessionFilterCompleted:
		return i18n.T("sessions.filter.completed")
	case hubclient.SessionFilterFailed:
		return i18n.T("sessions.filter.failed")
	default:
		return i18n.T("sessions.filter.all")
	}
}

func sessionBudget(item hubclient.SessionSummary) string {
	spent := strings.TrimSpace(item.SpentUSD)
	max := strings.TrimSpace(item.MaxBudgetUSD)
	switch {
	case spent != "" && max != "":
		return i18n.T("sessions.budget", spent, max)
	case spent != "":
		return i18n.T("sessions.budget.spent", spent)
	case max != "":
		return i18n.T("sessions.budget.max", max)
	default:
		return ""
	}
}
