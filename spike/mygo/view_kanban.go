package main

import (
	"strconv"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/spike/mygo/internal/spike"
)

// kanbanView checks dragging cards across and within five virtualized columns.
// Every card is an Element.Drag source and a ui.Drop[*spike.Card] target: a
// drop on a card inserts before it, a drop on the column appends. Lists are
// virtualized by ui.List, so fast scrolling should stay smooth.
func (a *app) kanbanView(c *ui.Context) {
	a.pageHeader(c, "2 · 看板拖拽 / Kanban drag", "5 列 × 50 张卡片。把卡片拖到另一列、拖到列内某张卡片之前（插到它上面），"+
		"或者拖到列空白处（追加到末尾）。一边拖一边快速上下滚动，观察是否跳帧、卡片是否重复或丢失。"+
		"拖动时指针旁应跟着卡片副本，悬停目标应有强调色边框。")

	ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
		ui.Textf(c, "cards %d", a.board.Len()).Bold()
		a.note(c, "· moves %d", a.moves)
		ui.Box(c).Grow(1)
		a.note(c, "drag: press + move ≥4 DIP · drop on card = insert before · Esc cancels")
	})
	if a.lastOp != "" {
		a.note(c, "%s", a.lastOp)
	}

	ui.ScrollHorizontal(c).Grow(1).Gap(12).Children(func() {
		for i := range a.board.Columns {
			a.kanbanColumn(c, i)
		}
	})
}

func (a *app) kanbanColumn(c *ui.Context, i int) {
	t := c.Theme()
	col := a.board.Columns[i]
	ui.Column(c).Width(240).FillHeight().Gap(8).Children(func() {
		ui.Row(c).Padding(2, 4).AlignItems(ui.Center).Children(func() {
			ui.Text(c, col.Title).Bold().FontSize(13)
			ui.Box(c).Grow(1)
			ui.Badge(c, strconv.Itoa(len(col.Cards)))
		})

		list := ui.List(c, &a.lists[i], len(col.Cards), func(j int) {
			a.kanbanCard(c, col, i, j)
		}).Grow(1).Padding(4).Radius(10).Background(t.Surface)

		// The list takes drops on its empty area, or between the cards.
		if card, ok := ui.Drop[*spike.Card](list); ok {
			a.move(card, i, len(col.Cards))
		}
		if _, over := ui.DragOver[*spike.Card](list); over {
			list.Border(2, t.Accent)
		}
	})
}

func (a *app) kanbanCard(c *ui.Context, col *spike.Column, colIndex, j int) {
	if j >= len(col.Cards) {
		return
	}
	t := c.Theme()
	card := col.Cards[j]
	el := ui.Box(c.Key(card.ID)).Margin(2).Padding(9, 10).Radius(8).
		Border(1, t.Border).Background(t.Background)
	el.Drag(card)
	el.Children(func() {
		ui.Text(c, card.Title).FontSize(12).Wrap()
		ui.Textf(c, "#%d", card.ID).FontSize(10).TextColor(t.TextMuted)
	})
	// Dropping on a card inserts the dragged card before it.
	if dropped, ok := ui.Drop[*spike.Card](el); ok {
		a.move(dropped, colIndex, j)
	}
	if _, over := ui.DragOver[*spike.Card](el); over {
		el.Border(2, t.Accent)
	}
	if el.Dragging() {
		el.Opacity(0.6)
	}
}
