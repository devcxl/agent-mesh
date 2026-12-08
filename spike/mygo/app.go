package main

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/devcxl/agent-mesh/spike/mygo/internal/spike"
)

const (
	pageIME       = "ime"
	pageKanban    = "kanban"
	pageDiff      = "diff"
	pageStream    = "stream"
	pageClipboard = "clipboard"
)

// pages lists the checks of issue #4 in the order the sidebar shows them.
var pages = []struct{ id, title string }{
	{pageIME, "1 · 中文 IME"},
	{pageKanban, "2 · 看板拖拽"},
	{pageDiff, "3 · 大 Diff"},
	{pageStream, "4 · 流式 Markdown"},
	{pageClipboard, "5 · 剪贴板图片"},
}

// app is the state every page shows. Its view builds the interface from it on
// the main thread; goroutines change it through Window.Update.
type app struct {
	win  *mygo.Window
	page string

	ime struct {
		multiline string
		single    string
		editor    *editor.State
	}

	board  *spike.Board
	lists  []ui.ListState
	moves  int
	lastOp string

	diff        *editor.DiffState
	diffSeed    int64
	diffLayout  int // 0 unified, 1 split
	diffChanged int
	diffHunk    int

	stream struct {
		running atomic.Bool
		visible atomic.Bool
		chunker *spike.Chunker
		text    string
		draft   string
		round   int
		sent    int
		list    ui.ListState
	}

	md markdown.Options

	clip struct {
		status string
		data   []byte
		src    ui.ImageSource
		kind   string
		w, h   float32
	}
}

func newApp() *app {
	a := &app{page: pageIME}

	// 1 · IME: a code editor over Go source whose comments are Chinese.
	a.ime.editor = &editor.State{Buffer: editor.NewBuffer(imeSource)}
	if lang := editor.LanguageNamed("Go"); lang != nil {
		a.ime.editor.Buffer.SetLanguage(lang)
	}

	// 2 · Kanban: five columns of fifty cards.
	a.board = spike.NewBoard("To do", "Doing", "Review", "Blocked", "Done")
	for i := range a.board.Columns {
		a.board.Fill(i, 50, a.board.Columns[i].Title)
	}
	a.lists = make([]ui.ListState, len(a.board.Columns))

	// 3 · Diff: 5,000 lines with 60 edited sites.
	a.diffSeed = 1
	a.diff = a.newDiffState(a.diffSeed, editor.DiffUnified)

	// 4 · Stream: one chunk every 20 ms.
	a.stream.chunker = spike.NewChunker(spike.StreamDoc(1))
	a.stream.round = 1

	a.clip.status = "No image read yet."
	return a
}

// newDiffState builds a diff of a fresh synthetic pair.
func (a *app) newDiffState(seed int64, layout editor.DiffLayout) *editor.DiffState {
	oldText, newText, changed := spike.SyntheticPair(seed, 5000, 60)
	a.diffChanged = changed
	oldBuf, newBuf := editor.NewBuffer(oldText), editor.NewBuffer(newText)
	if lang := editor.LanguageNamed("Go"); lang != nil {
		oldBuf.SetLanguage(lang)
		newBuf.SetLanguage(lang)
	}
	return &editor.DiffState{
		Old:          oldBuf,
		New:          newBuf,
		Layout:       layout,
		ContextLines: 3,
		HunkActions:  true,
	}
}

// view builds the window: a sidebar of the five checks beside the page.
func (a *app) view(c *ui.Context) {
	a.stream.visible.Store(a.page == pageStream)
	t := c.Theme()
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		ui.Column(c).Width(224).FillHeight().PaddingY(12).Background(t.Surface).Children(func() {
			ui.Text(c, "MyGo spike").FontSize(15).Bold().PaddingX(16)
			ui.Text(c, "v0.11.1 · issue #4").FontSize(11).TextColor(t.TextMuted).PaddingX(16).MarginBottom(10)
			ui.Sidebar(c, &a.page, func() {
				for _, p := range pages {
					ui.SidebarItem(c, p.id, nil, p.title)
				}
			}).Label("Checks")
			ui.Box(c).Grow(1)
			ui.Text(c, runtime.GOOS+"/"+runtime.GOARCH).FontSize(11).TextColor(t.TextMuted).PaddingX(16)
			ui.Text(c, runtime.Version()).FontSize(11).TextColor(t.TextMuted).PaddingX(16)
			ui.Text(c, sessionType()).FontSize(11).TextColor(t.TextMuted).PaddingX(16)
		})
		ui.Column(c).Grow(1).FillHeight().Padding(18).Gap(12).Children(func() {
			switch a.page {
			case pageIME:
				a.imeView(c)
			case pageKanban:
				a.kanbanView(c)
			case pageDiff:
				a.diffView(c)
			case pageStream:
				a.streamView(c)
			case pageClipboard:
				a.clipboardView(c)
			}
		})
	})
}

// pageHeader shows a page's title and what the human does on it.
func (a *app) pageHeader(c *ui.Context, title, instructions string) {
	t := c.Theme()
	ui.Text(c, title).FontSize(21).Bold()
	ui.Box(c).Padding(10, 12).Radius(8).Background(t.Surface).Children(func() {
		ui.Text(c, instructions).FontSize(12).Wrap().TextColor(t.TextMuted)
	})
}

// note shows a page's counters and the last action it took.
func (a *app) note(c *ui.Context, format string, args ...any) {
	ui.Textf(c, format, args...).FontSize(12).TextColor(c.Theme().TextMuted)
}

func sessionType() string {
	if s := os.Getenv("XDG_SESSION_TYPE"); s != "" {
		return "session: " + s
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		return "session: wayland"
	}
	if os.Getenv("DISPLAY") != "" {
		return "session: x11"
	}
	return "session: " + runtime.GOOS
}

// advanceStream appends the next chunk. It runs on the main thread, through
// Window.Update, so the state it changes is the view's alone.
func (a *app) advanceStream() {
	if !a.stream.running.Load() {
		return
	}
	chunk, ok := a.stream.chunker.Next()
	if !ok {
		a.stream.running.Store(false)
		return
	}
	a.stream.text += chunk
	a.stream.sent++
}

// tickLoop feeds the stream at 50 tokens a second while it runs and shows.
func (a *app) tickLoop(win *mygo.Window) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		if !a.stream.running.Load() || !a.stream.visible.Load() {
			continue
		}
		win.Update(a.advanceStream)
	}
}

func (a *app) toggleStream() {
	a.stream.running.Store(!a.stream.running.Load())
}

func (a *app) restartStream() {
	a.stream.round++
	a.stream.chunker = spike.NewChunker(spike.StreamDoc(a.stream.round))
	a.stream.text = ""
	a.stream.sent = 0
	a.stream.running.Store(true)
}

func (a *app) move(card *spike.Card, toCol, before int) {
	from := card.Col
	if !a.board.Move(card, toCol, before) {
		return
	}
	a.moves++
	verb := "moved"
	if from == toCol {
		verb = "reordered"
	}
	a.lastOp = fmt.Sprintf("%s card %d (%s → %s, index %d)",
		verb, card.ID, a.board.Columns[from].Title, a.board.Columns[toCol].Title, before)
}

func (a *app) runes(s string) string {
	return fmt.Sprintf("%d runes · %d lines", utf8.RuneCountInString(s), 1+strings.Count(s, "\n"))
}

const imeSource = `package demo

// 会话管理器保存每个 agent 会话的租约。
type Session struct {
	ID   int
	Name string
}

// Renew 续租；输入法组字时整段提交，撤销应一步回退。
func (s *Session) Renew(ctx context.Context) error {
	if err := s.lease.Extend(ctx); err != nil {
		return fmt.Errorf("续租失败 %d: %w", s.ID, err)
	}
	return nil
}
`

func main() {
	a := newApp()
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:     "MyGo v0.11.1 · issue #4 spike",
			Width:     1280,
			Height:    880,
			MinWidth:  1000,
			MinHeight: 640,
			StateKey:  "spike-main",
			Content:   ui.View(a.view),
		})
		a.win.OnClose(func(*mygo.CloseEvent) {
			a.stream.running.Store(false)
		})
		go a.tickLoop(a.win)
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
