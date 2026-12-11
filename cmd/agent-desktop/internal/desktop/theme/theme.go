// Package theme maps the Agent Mesh desktop "flight console" design tokens
// onto a MyGo ui.Theme.
//
// The palette is intentionally small and status-first: one accent, one danger,
// one warning and one success, with a calm neutral ramp. Radius 8 is used for
// controls and 12 for panels/dialogs; Spacing stays at MyGo's 4 DIP unit.
package theme

import "github.com/egoist/mygo/ui"

// Appearance preferences persisted by the settings screen.
const (
	System = "system"
	Light  = "light"
	Dark   = "dark"
)

// Normalize maps an unknown or empty preference to system.
func Normalize(preference string) string {
	switch preference {
	case Light, Dark:
		return preference
	default:
		return System
	}
}

// DarkFor resolves whether preference should render dark. The system
// preference follows MyGo's appearance (the root theme's Dark flag).
func DarkFor(preference string, systemDark bool) bool {
	switch Normalize(preference) {
	case Light:
		return false
	case Dark:
		return true
	default:
		return systemDark
	}
}

// FlightTheme returns the custom theme for the requested appearance.
func FlightTheme(dark bool) *ui.Theme {
	base := ui.LightTheme()
	if dark {
		base = ui.DarkTheme()
	}
	t := *base

	if dark {
		t.Dark = true
		t.Background = ui.Hex("#0D1117")
		t.Surface = ui.Hex("#151B23")
		t.SurfaceHover = ui.Hex("#1E2631")
		t.SurfacePressed = ui.Hex("#28313D")
		t.Border = ui.Hex("#28313D")
		t.Text = ui.Hex("#E6EBF2")
		t.TextMuted = ui.Hex("#99A5B4")
		t.Accent = ui.Hex("#7C9DFF")
		t.AccentHover = ui.Hex("#94B0FF")
		t.AccentPressed = ui.Hex("#668CF0")
		t.AccentText = ui.Hex("#0B1020")
		t.Danger = ui.Hex("#FF8A80")
		t.Warning = ui.Hex("#F0B25B")
		t.Success = ui.Hex("#4CC38A")
		t.Focus = ui.Hex("#7C9DFF")
		t.Selection = ui.RGBA(124, 157, 255, 0.34)
		t.Scrollbar = ui.RGBA(230, 235, 242, 0.32)
	} else {
		t.Dark = false
		t.Background = ui.Hex("#EEF1F4")
		t.Surface = ui.Hex("#FFFFFF")
		t.SurfaceHover = ui.Hex("#F4F6F8")
		t.SurfacePressed = ui.Hex("#E8ECF1")
		t.Border = ui.Hex("#D5DBE3")
		t.Text = ui.Hex("#101820")
		t.TextMuted = ui.Hex("#5A6675")
		t.Accent = ui.Hex("#2453D6")
		t.AccentHover = ui.Hex("#1F47BC")
		t.AccentPressed = ui.Hex("#1A3CA2")
		t.AccentText = ui.Hex("#FFFFFF")
		t.Danger = ui.Hex("#B3261E")
		t.Warning = ui.Hex("#B26A00")
		t.Success = ui.Hex("#17734A")
		t.Focus = ui.Hex("#2453D6")
		t.Selection = ui.RGBA(36, 83, 214, 0.22)
		t.Scrollbar = ui.RGBA(0, 0, 0, 0.30)
	}

	// Keep the accent in inactive windows; the rail and status chips must not
	// fade to gray when the window loses focus.
	t.InactiveAccent = t.Accent
	t.Radius = 8
	t.Spacing = 4
	return &t
}

// Apply installs the flight theme for preference on the root context. For the
// system preference it reads the appearance MyGo resolved for this frame
// (c.Theme().Dark) before replacing it, so the desktop follows the OS.
func Apply(c *ui.Context, preference string) {
	systemDark := c.Theme().Dark
	c.SetTheme(FlightTheme(DarkFor(preference, systemDark)))
}
