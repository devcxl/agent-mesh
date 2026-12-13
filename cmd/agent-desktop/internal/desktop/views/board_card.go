package views

import (
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

func (s *Shell) boardCard(c *ui.Context, board app.BoardState, col *kanban.Column, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	pending := board.Kanban.Pending(card.ID)
	el := ui.Box(c.Key(card.ID)).Margin(2).Padding(8).Radius(6).
		Background(t.Background).Border(1, t.Border)
	if pending {
		el.Border(1, t.Accent).Opacity(0.7)
	}
	if !readOnly {
		el.Drag(card)
	}
	el.OnClick(func() {
		if s.Actions != nil {
			s.Actions.SelectTask(card.ID)
		}
	})
	el.Children(func() {
		ui.Row(c).FillWidth().Gap(6).Children(func() {
			ui.Text(c, card.Title).FontSize(12).Wrap().Grow(1)
			if card.ActiveSessionID != "" {
				ui.Text(c, i18n.T("board.card.activeSession")).FontSize(9).TextColor(t.Success)
			} else if board.Queued[card.ID] != "" {
				ui.Text(c, i18n.T("board.card.queued")).FontSize(9).TextColor(t.Warning)
			}
		})
		if p := priorityText(card.Priority); p != "" {
			ui.Text(c, p).FontSize(9).TextColor(priorityColor(p, t))
		}
		if len(card.Tags) > 0 {
			ui.Row(c).Gap(4).MarginTop(3).Children(func() {
				for _, tag := range card.Tags {
					tagChip(c, tag)
				}
			})
		}
		meta := make([]string, 0, 3)
		if card.ParentTaskID != "" {
			meta = append(meta, i18n.T("board.card.parent"))
		}
		if card.ReviewNote != "" {
			meta = append(meta, i18n.T("board.card.review"))
		}
		if card.PreferredDeviceID != "" {
			meta = append(meta, i18n.T("board.card.device", shortID(card.PreferredDeviceID)))
		}
		if len(meta) > 0 {
			ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).MarginTop(2)
		}
	})
	if !readOnly {
		if dropped, ok := ui.Drop[*kanban.Card](el); ok && dropped != nil && dropped.ID != card.ID {
			if s.Actions != nil {
				s.Actions.MoveTask(dropped.ID, col.ID, card.ID)
			}
		}
		if _, over := ui.DragOver[*kanban.Card](el); over {
			el.Border(2, t.Accent)
		}
		if el.Dragging() {
			el.Opacity(0.6)
		}
	}
}

func tagChip(c *ui.Context, tag hubclient.TaskTag) {
	t := c.Theme()
	bg := t.Surface
	fg := t.TextMuted
	if parsed, ok := parseTagColor(tag.Color); ok {
		bg = parsed
		fg = contrastOn(parsed)
	}
	ui.Text(c, tag.Name).FontSize(9).Padding(1, 5).Radius(4).
		Background(bg).TextColor(fg)
}

// noticeColor distinguishes an error banner from a success banner. Tag,
// approval and graph notices share one string field on the wire; rendering a
// failed write in green was misleading.
func noticeColor(text string, t *ui.Theme) ui.Color {
	for _, marker := range []string{
		"失败", "无效", "只读", "无法", "错误", "不可用", "已回滚", "拒绝该操作",
		"failed", "invalid", "read-only", "cannot", "error", "unavailable", "rolled back", "rejected",
	} {
		if strings.Contains(text, marker) {
			return t.Danger
		}
	}
	return t.Success
}

func priorityColor(p string, t *ui.Theme) ui.Color {
	switch p {
	case "P0":
		return t.Danger
	case "P1":
		return t.Warning
	default:
		return t.TextMuted
	}
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// parseTagColor accepts "#rgb"/"#rrggbb"/"#rrggbbaa" and bare hex, without
// panicking on the free-form strings the Hub may store.
func parseTagColor(raw string) (ui.Color, bool) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if raw == "" {
		return ui.Transparent, false
	}
	for i := 0; i < len(raw); i++ {
		if !isHexDigit(raw[i]) {
			return ui.Transparent, false
		}
	}
	var rgb [3]uint8
	switch len(raw) {
	case 3:
		for i := 0; i < 3; i++ {
			rgb[i] = hexPair(raw[i], raw[i])
		}
	case 6, 8:
		for i := 0; i < 3; i++ {
			rgb[i] = hexPair(raw[2*i], raw[2*i+1])
		}
	default:
		return ui.Transparent, false
	}
	return ui.RGB(rgb[0], rgb[1], rgb[2]), true
}

func isHexDigit(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}

func hexPair(a, b byte) uint8 {
	v, err := strconv.ParseUint(string([]byte{a, b}), 16, 8)
	if err != nil {
		return 0
	}
	return uint8(v)
}

// contrastOn picks readable text for a chip background.
func contrastOn(c ui.Color) ui.Color {
	lum := (0.299*float64(c.R) + 0.587*float64(c.G)) / 255.0
	if lum > 0.6 {
		return ui.RGB(0x1a, 0x1a, 0x1a)
	}
	return ui.RGB(0xff, 0xff, 0xff)
}
