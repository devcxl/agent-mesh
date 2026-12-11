package platform

import (
	"fmt"
	"sync"

	"github.com/egoist/mygo"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// MenuItem describes one entry of the tray menu.
type MenuItem struct {
	ID       string
	Label    string
	Enabled  bool
	OnSelect func()
}

// Tray is the application's system tray icon. It exists for the whole process
// lifetime and may be driven from any goroutine after construction.
type Tray struct {
	tray *mygo.Tray

	mu    sync.Mutex
	count int
}

// NewTray creates the tray icon with the built-in generated icon and menu.
// It must be called after the application is ready.
func NewTray(items []MenuItem) (*Tray, error) {
	menu := mygo.NewMenu(nil)
	for _, item := range items {
		mi := &mygo.MenuItem{ID: item.ID, Label: item.Label, Disabled: !item.Enabled}
		if item.OnSelect != nil {
			fn := item.OnSelect
			mi.Click = func(*mygo.MenuItem, *mygo.Window) {
				go fn()
			}
		}
		menu.Append(mi)
	}
	t := &Tray{}
	native, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "agent-mesh",
		Icon:           trayIconPNG(),
		IconIsTemplate: true,
		Title:          "",
		ToolTip:        "Agent Mesh",
		Menu:           menu,
	})
	if err != nil {
		return nil, fmt.Errorf("desktop platform: create tray: %w", err)
	}
	t.tray = native
	return t, nil
}

// SetPendingApprovals updates the tray title and tooltip with the current
// number of pending approvals. On platforms without a tray title only the
// tooltip changes; the placeholder remains useful for phase 1.
func (t *Tray) SetPendingApprovals(n int) {
	if t == nil || t.tray == nil {
		return
	}
	t.mu.Lock()
	t.count = n
	t.mu.Unlock()

	title := ""
	tip := "Agent Mesh"
	if n > 0 {
		title = fmt.Sprintf(" %d ", n)
		tip = i18n.T("tray.pendingTooltip", n)
	}
	t.tray.SetTitle(title)
	t.tray.SetToolTip(tip)
}

// Destroy removes the tray icon.
func (t *Tray) Destroy() {
	if t != nil && t.tray != nil {
		t.tray.Destroy()
	}
}

// Notify shows a desktop notification. Failures (permission denied, missing
// notification daemon) are returned so callers can log them; they must never
// break the UI.
func Notify(id, title, body string) error {
	n := mygo.NewNotification(mygo.NotificationOptions{
		ID:    id,
		Title: title,
		Body:  body,
	})
	return n.Show()
}
