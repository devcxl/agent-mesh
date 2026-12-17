package platform

import (
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// WindowOptions are the subset of MyGo window options the shell uses.
type WindowOptions struct {
	Title     string
	Width     int
	Height    int
	MinWidth  int
	MinHeight int
	StateKey  string
}

// Run starts the MyGo event loop. It returns when the application quits.
func Run() error { return mygo.App.Run() }

// WhenReady schedules fn to run once the application loop is ready.
func WhenReady(fn func()) { mygo.App.WhenReady(fn) }

// Quit asks the application to exit.
func Quit() { mygo.App.Quit() }

// SetAppName sets the application name used by notifications and the single
// instance lock. Call it before Run.
func SetAppName(name string) { mygo.App.SetName(name) }

// NewWindow creates the main window with native UI content from view.
func NewWindow(opts WindowOptions, view func(*ui.Context)) *Window {
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:     opts.Title,
		Width:     opts.Width,
		Height:    opts.Height,
		MinWidth:  opts.MinWidth,
		MinHeight: opts.MinHeight,
		StateKey:  opts.StateKey,
		Content:   ui.View(view),
	})
	return &Window{win: win}
}

// Window is a small facade over *mygo.Window for the application layer.
type Window struct {
	win *mygo.Window
}

// WrapWindow exposes an existing MyGo window through the facade.
func WrapWindow(win *mygo.Window) *Window { return &Window{win: win} }

// Native returns the underlying MyGo window.
func (w *Window) Native() *mygo.Window {
	if w == nil {
		return nil
	}
	return w.win
}

// Show brings the window back on screen.
func (w *Window) Show() {
	if w != nil && w.win != nil {
		w.win.Show()
	}
}

// Hide minimizes/hides the window without quitting the application.
func (w *Window) Hide() {
	if w != nil && w.win != nil {
		w.win.Hide()
	}
}

// Focus raises and focuses the window.
func (w *Window) Focus() {
	if w != nil && w.win != nil {
		w.win.Focus()
		w.win.Restore()
	}
}

// SetTitle updates the window title.
func (w *Window) SetTitle(title string) {
	if w != nil && w.win != nil {
		w.win.SetTitle(title)
	}
}

// OnClose registers a callback for close requests.
func (w *Window) OnClose(fn func()) func() {
	if w == nil || w.win == nil {
		return func() {}
	}
	return w.win.OnClose(func(*mygo.CloseEvent) { fn() })
}

// OnCloseEvent registers a cancellable callback for close requests.
func (w *Window) OnCloseEvent(fn func(*mygo.CloseEvent)) func() {
	if w == nil || w.win == nil {
		return func() {}
	}
	return w.win.OnClose(fn)
}

// Update runs fn on the UI thread and redraws the window. It is the only
// cross-goroutine mutation path used by the application.
func (w *Window) Update(fn func()) {
	if w != nil && w.win != nil {
		w.win.Update(fn)
	}
}

// Invalidate marks the native view dirty on the UI thread.
func (w *Window) Invalidate() {
	if w != nil && w.win != nil {
		w.win.Invalidate()
	}
}
