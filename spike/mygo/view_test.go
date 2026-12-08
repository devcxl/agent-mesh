package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

// TestViewsBuild drives the real views without a window: the sidebar switches
// pages, and each page's first frame shows its heading. It catches API misuse
// that only shows when a frame is built.
func TestViewsBuild(t *testing.T) {
	a := newApp()
	tt := ui.NewTester(a.view, 1280, 880)

	if !tt.HasText("1 · 中文 IME") {
		t.Fatalf("the IME page is missing; texts: %v", tt.Texts())
	}

	cases := []struct{ item, want string }{
		{"2 · 看板拖拽", "cards 250"},
		{"3 · 大 Diff", "Collapse all"},
		{"4 · 流式 Markdown", "20 ms / token"},
		{"5 · 剪贴板图片", "No image yet."},
	}
	for _, tc := range cases {
		if err := tt.Click(tc.item); err != nil {
			t.Fatalf("click %q: %v", tc.item, err)
		}
		if !tt.HasText(tc.want) {
			t.Fatalf("%q page does not show %q; texts: %v", tc.item, tc.want, tt.Texts())
		}
	}
}

// TestStreamAppendsAndKeepsInput checks that a chunk appends Markdown and that
// the focused input keeps the text typed into it.
func TestStreamAppendsAndKeepsInput(t *testing.T) {
	a := newApp()
	tt := ui.NewTester(a.view, 1280, 880)
	if err := tt.Click("4 · 流式 Markdown"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("Focus test: 边流式输出边输入"); err != nil {
		t.Fatal(err)
	}
	tt.Type("会话管理器 session")

	a.stream.running.Store(true)
	for range 40 {
		a.advanceStream()
	}
	tt.Frame()
	if !tt.HasText("Stream round") {
		t.Fatalf("the streamed heading is missing; texts: %v", tt.Texts())
	}
	if a.stream.draft != "会话管理器 session" {
		t.Fatalf("draft = %q after 40 chunks", a.stream.draft)
	}
	if !tt.Focused("Focus test: 边流式输出边输入") {
		t.Fatalf("the input lost the focus; texts: %v", tt.Texts())
	}
	if active, _ := tt.TextInputActive(); !active {
		t.Fatal("no text input is active")
	}
}

// TestRegenerateReplacesTheDiff checks that Regenerate swaps in a new pair.
func TestRegenerateReplacesTheDiff(t *testing.T) {
	a := newApp()
	oldNew := a.diff.New
	a.regenerateDiff()
	if a.diff.New == oldNew {
		t.Fatal("Regenerate kept the old buffer")
	}
	if a.diffSeed != 2 || a.diffChanged == 0 {
		t.Fatalf("seed = %d, changed = %d", a.diffSeed, a.diffChanged)
	}
}

// TestKanbanMoveUpdatesTheBoard checks the view's move path, which drag and
// drop call.
func TestKanbanMoveUpdatesTheBoard(t *testing.T) {
	a := newApp()
	card := a.board.Columns[0].Cards[0]
	a.move(card, 3, 0)
	if card.Col != 3 || a.moves != 1 || a.lastOp == "" {
		t.Fatalf("col = %d, moves = %d, last = %q", card.Col, a.moves, a.lastOp)
	}
	if got := a.board.Len(); got != 250 {
		t.Fatalf("cards = %d, want 250", got)
	}
}
