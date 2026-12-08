# MyGo v0.11.1 five-check spike (issue #4)

Throwaway harness for the desktop UI spike in
[`docs/architecture/roadmap.md`](../../../docs/architecture/roadmap.md).
It is an independent Go module: it is not in `go.work` or the root module;
its own `desktop-spike` workflow runs the automated checks.

> **Status: pending human verification.** Nothing here is a pass. The five
> checks need a person at a real desktop with an IME, a GPU and a clipboard.
> Record what you see in [RESULTS.md](RESULTS.md); do not change this file's
> pass criteria to match an observation.

## What it is

One window, five pages in a sidebar, each page a check of issue #4:

| # | Check | Page id | Model |
|---|---|---|---|
| 1 | Chinese IME in a multiline field and a code editor | `ime` | plain strings, `ui.TextArea`, `ui/editor.State` |
| 2 | Kanban drag across five virtualized columns | `kanban` | `spike.Board`, `ui.List`, `Element.Drag`, `ui.Drop[*Card]` |
| 3 | 5,000-line diff, collapsible hunks, highlighting | `diff` | `spike.SyntheticPair`, `ui/editor.DiffState` |
| 4 | Streaming Markdown at ~50 tokens/s without focus theft | `stream` | `spike.Chunker`, `ui/markdown.Stream`, `Window.Update` |
| 5 | Clipboard image paste | `clipboard` | `mygo.Clipboard.ReadImage`, `ui.DecodeImage`, `mygo.Dialog.Open` |

Pure logic (board moves, diff parsing/generation, chunking) is in
`internal/spike` and is tested without a window.

## Run

Go 1.27.4 was used. MyGo v0.11.1 requires Go 1.27.3+.

The repository root has a `go.work` that lists only the root module. This
module is deliberately not in it, so every command here passes `GOWORK=off`
(the `Makefile` does it for you).

```sh
cd spike/mygo
export GOWORK=off
export GOPROXY=https://proxy.golang.org,direct

go run .                  # run the harness
go test ./...             # logic + headless view tests
go vet ./...
go build .                # one binary, ./mygo (gitignored)

go tool mygo dev          # live reload, rebuilds on .go changes
go tool mygo build        # packaged app in build/ (desktop entry, deb, rpm, tar.gz)
```

### Linux

Native UI needs GTK 3 at runtime; no WebKitGTK, no dev headers, no cgo.

```sh
sudo apt install libgtk-3-0        # Debian/Ubuntu
cd spike/mygo && GOWORK=off go run .
```

- X11: `DISPLAY=:0`, or force it with `GDK_BACKEND=x11`.
- Wayland: start under the Wayland session, or `GDK_BACKEND=wayland`.
- IME: fcitx5 or ibus with a Chinese engine; the candidate window is drawn by
  the IME, positioned at the caret MyGo reports.

Verified in this container: the packaged binary started on X11 (`DISPLAY=:0.0`)
and ran for 8 s with no output until `timeout` killed it. That is not a visual
check.

### macOS

Go alone builds it (pure Go, no Xcode project, no cgo). Run `go run .` from
Terminal, or `go tool mygo dev` for live reload. IME: 简体拼音 (or any input
source) in System Settings → Keyboard. Candidate window position and undo
grouping are what to watch.

### Windows 10/11

Go alone builds it; WebView2 is not needed for this native-UI app. Run
`go run .` from PowerShell, or `go tool mygo dev`. IME: 微软拼音.

### Cross-compiling

From linux/amd64, these all succeeded with `CGO_ENABLED=0` (the default) and no
extra toolchain:

```sh
GOWORK=off GOOS=windows GOARCH=amd64 go build -o /tmp/spike.exe .
GOWORK=off GOOS=darwin  GOARCH=arm64 go build -o /tmp/spike .
GOWORK=off GOOS=darwin  GOARCH=amd64 go build -o /tmp/spike .
GOWORK=off GOOS=linux   GOARCH=arm64 go build -o /tmp/spike .
```

`go tool mygo build -platform darwin/universal,windows/amd64,linux/amd64`
should package all three, but only `linux/amd64` was exercised here (it
produced the executable, `.desktop`, `.deb`, `.rpm`, `.tar.gz`, `PKGBUILD`,
`install.sh`).

## The five checks

Each page states what to do. The pass criteria below are issue #4's.

1. **IME** — type 会话管理器 with pinyin in both fields. Pass: the candidate
   window sits at the caret, every committed character appears once, Escape
   cancels an unfinished composition, and one undo removes a composition.
   Fail signal: candidate box at the window corner, swallowed or doubled
   characters, or fragments left after Escape.
2. **Kanban** — drag a card to another column and to a position inside a
   column; drag to the column's empty area to append; scroll fast while
   dragging. Pass: smooth, no duplicated/lost cards, drop target highlighted,
   counts stay 250. Fail: dropped cards vanish, ghost lags, or frames stutter.
3. **Diff** — scroll the whole 5,000-line diff, expand a single hunk with its
   separator, `Collapse all`, `Next change`, `Regenerate`. Pass: collapsed
   context, syntax colors, +/- markers, and smooth scrolling. Fail: long
   freezes or missing highlighting.
4. **Streaming Markdown** — focus the input, keep typing while the document
   grows; `Pause`/`Resume`. Pass: the list follows the end, the input keeps
   caret/text, the code fence and table render without flicker. Fail: focus
   jumps out of the input, typed characters are lost, or the frame rate
   collapses.
5. **Clipboard image** — take a screenshot, press Cmd/Ctrl+V or `Paste image`.
   Pass: PNG byte count, pixel size and a preview appear. Fail: `ReadImage`
   returns nil or the app crashes. The fallback is `Choose file…`, then a
   plain `os.ReadFile` + `ui.DecodeImage`.

## API surface this spike uses (v0.11.1)

Imports: `github.com/egoist/mygo`, `.../ui`, `.../ui/editor`,
`.../ui/markdown`, `.../transfer` (not used), and the local
`internal/spike`.

### App, window, view

```go
func main() {
	a := newApp()
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:    "MyGo v0.11.1 · issue #4 spike",
			Width:    1280, Height: 880,
			MinWidth: 1000, MinHeight: 640,
			StateKey: "spike-main",                 // restores bounds on relaunch
			Content:  ui.View(a.view),              // native UI, no page
		})
		a.win.OnClose(func(*mygo.CloseEvent) { a.stream.running.Store(false) })
		go a.tickLoop(a.win)
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
```

`ui.View(view func(c *ui.Context)) *ui.Content` is the `mygo.Content`
implementation. The view runs on the main thread after `NewWindow` returned,
so it may read `a.win`.

### State and redraw from a goroutine

```go
func (a *app) advanceStream() {           // main thread
	if !a.stream.running.Load() {
		return
	}
	if chunk, ok := a.stream.chunker.Next(); ok {
		a.stream.text += chunk
		a.stream.sent++
	} else {
		a.stream.running.Store(false)
	}
}

for range time.NewTicker(20 * time.Millisecond).C {
	if a.stream.running.Load() && a.stream.visible.Load() {
		win.Update(a.advanceStream)       // runs fn on the main thread, redraws
	}
}
```

`Window.Update(fn)` is the only cross-goroutine state path used here.
`Window.Invalidate()` marks the view dirty on the main thread. There is no
signal/observable API: a view is a plain function of fields on `app`, and any
mutation is followed by a redraw.

### Layout and widgets

```go
ui.Row(c).Fill().Background(t.Background).Children(func() {
	ui.Column(c).Width(224).FillHeight().Background(t.Surface).Children(func() {
		ui.Sidebar(c, &a.page, func() {
			ui.SidebarItem(c, pageIME, nil, "1 · 中文 IME")
		}).Label("Checks")
	})
	ui.Column(c).Grow(1).Padding(18).Gap(12).Children(func() {
		ui.Text(c, "title").FontSize(21).Bold()
		ui.Text(c, "muted").Wrap().FontSize(12).TextColor(t.TextMuted)
	})
})
```

Style helpers are chainable methods on `ui.Element`: `Fill`, `Grow`,
`Width/Height`, `MinWidth`, `Padding`, `Margin`, `Gap`, `Radius`, `Border`,
`Background`, `TextColor`, `FontSize`, `Bold`, `Wrap`, `Opacity`, `Disabled`,
`Tooltip`, `Label`, `MaxWidth`, `Margin(ui.Auto)`, and so on.

Inputs used: `ui.TextArea(c, &s)`, `ui.TextInput(c, &s)`,
`ui.PrimaryButton(c, label)`, `ui.Button(c, label)`, `ui.Segmented(c, &i, ...)`,
`ui.Badge`, `ui.Spinner`, `ui.Divider`, `ui.Image(c, src)`.

### Virtualized list and in-window drag/drop

```go
list := ui.List(c, &a.lists[i], len(col.Cards), func(j int) {
	card := col.Cards[j]
	el := ui.Box(c.Key(card.ID)).Padding(9, 10).Radius(8).
		Border(1, t.Border).Background(t.Background)
	el.Drag(card)                                   // typed drag source
	if dropped, ok := ui.Drop[*spike.Card](el); ok { // insert before row j
		a.move(dropped, i, j)
	}
	if _, over := ui.DragOver[*spike.Card](el); over {
		el.Border(2, t.Accent)
	}
	el.Children(func() { ui.Text(c, card.Title).FontSize(12).Wrap() })
}).Grow(1)

if card, ok := ui.Drop[*spike.Card](list); ok {     // empty area: append
	a.move(card, i, len(col.Cards))
}
```

`ui.ListState` also has `Key func(int) any`, `Selected *int`,
`Selection Selector`, `FollowEnd`, `Reorder func([]int, int)`,
`DragRows func([]int) any`, `ScrollTo`, `Visible`, and `Handle` (Focus,
Bounds). This spike does not set `Reorder`: typed `Drop` on each card gives an
exact insert index within and across columns, and mixing both drag systems
would double-handle the gesture. Consequence: no "gap" indicator between rows
while dragging, unlike `Reorder`; the highlight is on the card that will be
inserted before.

### Code editor and diff viewer (`ui/editor`)

```go
st := &editor.State{Buffer: editor.NewBuffer(src)}
if lang := editor.LanguageNamed("Go"); lang != nil {
	st.Buffer.SetLanguage(lang)          // syntax highlighting
}
editor.View(c, st).Grow(1).FillWidth().AutoFocus()

d := &editor.DiffState{
	Old: editor.NewBuffer(oldText), New: editor.NewBuffer(newText),
	Layout: editor.DiffUnified,          // editor.DiffSplit for side by side
	ContextLines: 3, HunkActions: true,
}
editor.DiffView(c, d).Grow(1).FillWidth()
d.CollapseAll(); d.ExpandAll(); d.GoToHunk(i)
added, deleted := d.Stats(); n := len(d.Hunks())
```

`DiffState` keeps scroll position, expanded context and selection across
frames. `Old`/`New` are `*editor.Buffer`; replacing them re-diffs. Large
texts compare off the main thread: `d.Comparing()` is true until done.

### Streaming Markdown (`ui/markdown`)

```go
ui.List(c, &a.stream.list, 1, func(int) {
	markdown.Stream(c, a.stream.text, &a.md)
}).Grow(1)

a.stream.list.FollowEnd = true
a.stream.list.FollowAnimation = &ui.Smooth
```

`markdown.View` renders a finished document; `Stream` renders one that grows.
Tables, fenced code, alerts, math and task lists are supported.

### Clipboard image and the file fallback

```go
data := mygo.Clipboard.ReadImage()      // PNG bytes, nil when there is none
if len(data) == 0 {
	// no binary image: fall back to the file picker
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:  a.win,
		Filters: []mygo.FileFilter{{Name: "Images", Extensions: []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "svg"}}},
	})
	_ = paths; _ = err
}
src, err := ui.DecodeImage(data)        // PNG/JPEG/GIF/BMP/WebP/SVG
w, h := ui.ImageSize(src)
ui.Image(c, src)
mygo.Clipboard.WriteImage(pngBytes)     // round trip, PNG only
```

Window shortcut: `c.OnWindowShortcut(ui.Super|ui.Ctrl, ui.KeyV, fn)`
(`ui.Super` on macOS, `ui.Ctrl` elsewhere; element-local shortcuts use
`c.Shortcut(mods, key)` or `Element.Shortcut`).

### Headless testing (`ui.Tester`)

```go
tt := ui.NewTester(a.view, 1280, 880)
if err := tt.Click("2 · 看板拖拽"); err != nil { /* ... */ }
tt.Type("会话管理器 session")
tt.Frame()                 // build one frame with the clock still
tt.HasText("cards 250")    // text the last frame shows
tt.Focused("Focus test: 边流式输出并输入")
tt.TextInputActive()       // active, noInputMethod
```

`Tester` renders in memory, needs no window, GPU or display server, and was
used here for the view and focus test. `ui.Render` returns an `*image.RGBA`
for snapshots.

## Missing or approximated capabilities

| Need | v0.11.1 reality | What this spike does |
|---|---|---|
| `ui.NewSignal` reactive state | Does not exist (no signals, observables or atoms in `ui`) | State is fields on `app`; mutate and let the frame rebuild (`Window.Update` from goroutines) |
| Kanban widget | No kanban/board widget | `ui.List` per column + `Element.Drag` / `ui.Drop[*Card]`; counters in the page header |
| Cross-column drag with native transfer | In-window typed drag exists (`Drag`/`Drop`/`DragOver`); native transfer exists (`DragData`/`DropData` with `transfer.Format`) | Typed in-window drag only; no cross-window/cross-app card drag |
| Exact-position insert indicator | `ListState.Reorder` shows a gap between rows but cannot be mixed with element `Drop` | Card-level drop (insert before) + column drop (append); no gap indicator |
| Diff viewer in `ui` root | Lives in `ui/editor` (`DiffView`, `DiffState`); supports split/unified, inline highlighting, hunk actions, collapse/expand, annotations | `editor.DiffView` with `ContextLines: 3`, `Collapse all`/`Expand all`/`Next change`/`Regenerate` |
| Code editor in `ui` root | `ui/editor` (`Buffer`, `State`, `View`), IME composition handled | `editor.View` on a Go buffer |
| Markdown in `ui` root | `ui/markdown` (`View`, `Stream`, `Options`, `Theme`) | `markdown.Stream` fed by `Window.Update` |
| Clipboard image formats | `Clipboard.ReadImage() []byte` returns PNG only (converted); `WriteImage` takes PNG | Show PNG bytes/size/preview; no per-format negotiation |
| Clipboard *file* paste | Clipboard `ReadFiles`, `Read("image/png")` via `ReadFormat`; drag & drop via `transfer` | Not implemented on the page; documented fallback is the file picker |
| Querying IME candidate geometry | No API; the platform/IME draws it; MyGo reports caret rect | Visual check only |
| Tray / notifications / deep links / single instance | Present in v0.11.1 (`NewTray`, `NewNotification`, `App.OnOpenURL`, `App.RegisterURLScheme`, `App.RequestSingleInstanceLock`, `App.OnSecondInstance`) | Not exercised here (outside the five checks) |
| WebView fallback | Present (`mygo.WindowOptions{URL: ...}`, `mygo.WebView`, `mygo.SetFrontend`), but this module does not use a webview | Boundary recorded in the roadmap; not wired up |

## Automated tests

`go test ./...` covers:

- `internal/spike`: board fill/move/reorder invariants (no duplicates, counts),
  unified-diff parsing (counts, multi-file, bad header), synthetic pair
  determinism and line count, chunker round-trip and stream document shape.
- root package: the real views build in `ui.Tester` (sidebar navigation and
  each page's first frame), a streamed chunk appends while a focused input
  keeps its text and focus, `Regenerate` swaps the diff, and the kanban move
  path updates the board.

What tests cannot cover: candidate-window position, drag feel, scroll frame
rate, visual highlighting quality, clipboard/desktop integration. Those are
the human checks.

Automated GHA matrix (ubuntu/macos/windows build + headless UI tests; Linux Xvfb launch smoke) covers build/runtime smoke; visual IME/drag/diff/stream/clipboard checks remain manual on macOS/Windows.

## Build and test results on this machine

linux/amd64, Go 1.27.4-X, no display server used by tests (Tester renders in
memory):

| Command | Result |
|---|---|
| `gofmt -l .` | clean |
| `go vet ./...` | pass |
| `go test ./...` | pass (root + internal/spike) |
| `go build .` (linux/amd64) | pass, 19 MB |
| `GOOS=windows GOARCH=amd64 go build` | pass, 21 MB, no cgo, no toolchain |
| `GOOS=darwin GOARCH=arm64 go build` | pass, 18 MB |
| `GOOS=darwin GOARCH=amd64 go build` | pass, 20 MB |
| `GOOS=linux GOARCH=arm64 go build` | pass, 18 MB |
| `go tool mygo vet .` | pass |
| `go tool mygo build -platform linux/amd64` | pass (binary, desktop entry, deb, rpm, tar.gz) |
| `./build/linux-amd64/mygo-spike` on X11 | started, ran 8 s until killed; no output |

Go 1.27.4 vs MyGo's `go 1.27.3`: no incompatibility; the module builds, tests
and runs. `cmd/mygo` ships in the module and the app's `go.mod` has
`tool github.com/egoist/mygo/cmd/mygo`, so `go tool mygo` resolves to v0.11.1.
No `//go:build` tag is needed for the native-UI desktop build; only the
platform-specific files inside MyGo select the backend.

## Fallback boundary for the roadmap

Record in `docs/architecture/roadmap.md` when the human run is in:

- If **IME** fails in the native widgets: the editing surface falls back to a
  MyGo **WebView** window (HTML `<textarea>` / a web editor), which reintroduces
  a webview dependency and the WebKitGTK 4.1 prerequisite on Linux.
- If **diff** performance fails at 5,000 lines: lazy per-file diffs plus
  chunked hunks (`ContextLines`, per-hunk expand), or a virtualized text list
  with manual collapse instead of `editor.DiffState`.
- If **kanban** drag fails: card menu actions (Move to column…) and
  column up/down buttons, dropping drag as a requirement.
- If **streaming** still steals focus or drops characters: batch Markdown
  re-rendering at 100 ms and put the composer in its own window or a WebView.
- If **clipboard image** fails: file picker and drag & drop only; attachments
  come from a path, not the clipboard.

The spike never claims these are needed; it records what to do if a check
fails.
