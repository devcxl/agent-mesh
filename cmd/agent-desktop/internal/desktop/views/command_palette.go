package views

import (
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/command"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// commandPalette binds Ctrl/Cmd+K to the accessible MyGo command palette:
// navigation, workspace switching, refresh, appearance/locale quick actions,
// node restart and sign-out.
func (s *Shell) commandPalette(c *ui.Context, st app.State) {
	if st.Phase != app.PhaseReady {
		s.palette.Open = false
		return
	}
	s.palette.Label = i18n.T("command.label")
	s.palette.Placeholder = i18n.T("command.placeholder")
	s.palette.EmptyText = i18n.T("command.empty")
	items := []command.Item{
		{ID: "nav:board", Title: i18n.T("command.gotoBoard"), Keywords: "board kanban"},
		{ID: "nav:sessions", Title: i18n.T("command.gotoSessions"), Keywords: "sessions history transcript"},
		{ID: "nav:files", Title: i18n.T("command.gotoFiles"), Keywords: "files attachments upload storage"},
		{ID: "nav:approvals", Title: i18n.T("command.gotoApprovals"), Keywords: "approvals inbox"},
		{ID: "nav:tags", Title: i18n.T("command.gotoTags"), Keywords: "tags vocabulary"},
		{ID: "nav:admin", Title: i18n.T("command.gotoAdmin"), Keywords: "admin console workspaces members devices agents"},
		{ID: "nav:settings", Title: i18n.T("command.gotoSettings"), Keywords: "settings preferences theme language"},
		{ID: "action:refresh", Title: i18n.T("command.refresh"), Keywords: "reload sync"},
		{ID: "action:restart-node", Title: i18n.T("command.restartNode"), Keywords: "node agent restart"},
		{ID: "action:sign-out", Title: i18n.T("command.signOut"), Keywords: "logout sign out"},
	}
	for _, ws := range st.Workspaces {
		ws := ws
		detail := i18n.T("command.workspaceDetail")
		if ws.ID == st.CurrentWorkspace {
			detail = i18n.T("command.workspaceCurrent")
		}
		items = append(items, command.Item{
			ID:     "ws:" + ws.ID,
			Title:  i18n.T("command.switchWorkspace", ws.Name),
			Detail: detail,
		})
	}
	for _, preference := range []string{"light", "dark", "system"} {
		items = append(items, command.Item{
			ID:    "theme:" + preference,
			Title: i18n.T("command.theme", themeLabel(preference)),
		})
	}
	items = append(items,
		command.Item{ID: "locale:zh-CN", Title: i18n.T("command.locale", i18n.T("settings.language.zh"))},
		command.Item{ID: "locale:en", Title: i18n.T("command.locale", i18n.T("settings.language.en"))},
		command.Item{ID: "locale:system", Title: i18n.T("command.locale", i18n.T("settings.language.system"))},
	)
	id, chosen := command.Palette(c, &s.palette, items)
	if chosen {
		s.runCommand(id, st)
	}
}

func themeLabel(preference string) string {
	switch preference {
	case "light":
		return i18n.T("settings.appearance.light")
	case "dark":
		return i18n.T("settings.appearance.dark")
	default:
		return i18n.T("settings.appearance.system")
	}
}

func (s *Shell) runCommand(id string, st app.State) {
	if s.Actions == nil {
		return
	}
	switch {
	case id == "nav:board":
		s.Actions.SelectTab(app.TabBoard)
	case id == "nav:sessions":
		s.Actions.SelectTab(app.TabSessions)
	case id == "nav:files":
		s.Actions.SelectTab(app.TabFiles)
	case id == "nav:approvals":
		s.Actions.SelectTab(app.TabApprovals)
	case id == "nav:tags":
		s.Actions.SelectTab(app.TabTags)
	case id == "nav:admin":
		s.Actions.SelectTab(app.TabAdmin)
	case id == "nav:settings":
		s.Actions.SelectTab(app.TabSettings)
	case id == "action:refresh":
		s.Actions.Refresh()
	case id == "action:restart-node":
		s.Actions.RestartNode()
	case id == "action:sign-out":
		s.Actions.Logout()
	case strings.HasPrefix(id, "ws:"):
		s.Actions.SelectWorkspace(strings.TrimPrefix(id, "ws:"))
	case strings.HasPrefix(id, "theme:"):
		s.Actions.SetTheme(strings.TrimPrefix(id, "theme:"))
	case strings.HasPrefix(id, "locale:"):
		_ = s.Actions.SetLocale(strings.TrimPrefix(id, "locale:"))
	}
}
