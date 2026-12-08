package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

// streamView checks that appending Markdown at 50 tokens a second neither
// flickers nor steals the focus: the list follows its end while the input
// above it keeps its caret and its characters.
func (a *app) streamView(c *ui.Context) {
	t := c.Theme()
	a.pageHeader(c, "4 · 流式 Markdown / Streaming Markdown", "文档每 20 ms 追加一个 token（约 50 token/s），带围栏代码块和表格。"+
		"先在下方输入框点一下并持续打中文/英文，观察光标是否被抢走、字符是否丢失；再 Pause/Resume 验证断点续流。"+
		"列表应跟随末尾，代码块闭合后应高亮，表格不应闪烁。")

	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		label := "Pause"
		if !a.stream.running.Load() {
			label = "Resume"
		}
		if ui.PrimaryButton(c, label).Width(96).Clicked() {
			a.toggleStream()
		}
		if ui.Button(c, "Restart").Clicked() {
			a.restartStream()
		}
		a.note(c, "%d tokens · round %d · %d remaining",
			a.stream.sent, a.stream.round, a.stream.chunker.Len()-a.stream.sent)
		if !a.stream.running.Load() && a.stream.chunker.Done() {
			ui.Badge(c, "done")
		}
		ui.Box(c).Grow(1)
		ui.Text(c, "20 ms / token").FontSize(12).TextColor(t.TextMuted)
	})

	ui.TextInput(c, &a.stream.draft).Label("Focus test: 边流式输出边输入").FillWidth()
	if a.stream.draft != "" {
		a.note(c, "input holds %d runes, untouched by the stream", len([]rune(a.stream.draft)))
	}

	a.stream.list.FollowEnd = true
	a.stream.list.FollowAnimation = &ui.Smooth
	ui.List(c, &a.stream.list, 1, func(int) {
		ui.Column(c).Padding(16).FillWidth().Children(func() {
			if a.stream.text == "" {
				ui.Text(c, "Press Resume to stream.").TextColor(t.TextMuted)
				return
			}
			markdown.Stream(c, a.stream.text, &a.md)
		})
	}).Grow(1).FillWidth().Padding(0, 4).Radius(8).Border(1, t.Border)
}
