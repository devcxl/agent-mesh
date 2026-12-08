package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// imeView checks Chinese input in a multiline field and in the code editor.
// The candidate window is drawn by the OS near the caret; MyGo forwards the
// composition to the widget and asks the platform where the caret is.
func (a *app) imeView(c *ui.Context) {
	t := c.Theme()
	a.pageHeader(c, "1 · 中文 IME / Chinese input", "启用拼音输入法（macOS 简体拼音 / Linux fcitx5 或 ibus / Windows 微软拼音）。"+
		"在多行框和代码编辑器里输入「会话管理器」，观察候选框是否贴着光标、是否有吞字；"+
		"在编辑器里按 Esc 取消一次未上屏的拼音，再按 Cmd/Ctrl+Z 检查是否一步撤销整段组字。")

	ui.Row(c).Grow(1).Gap(16).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c).Grow(1).Gap(8).Children(func() {
			ui.Text(c, "多行输入 (ui.TextArea)").Bold()
			ui.TextArea(c, &a.ime.multiline).Label("多行输入").Height(170).FillWidth()
			a.note(c, "%s", a.runes(a.ime.multiline))

			ui.Text(c, "单行输入 (ui.TextInput)").Bold().MarginTop(4)
			ui.TextInput(c, &a.ime.single).Label("单行输入").FillWidth()
			a.note(c, "%s", a.runes(a.ime.single))

			ui.Text(c, "观察点").FontSize(12).Bold().MarginTop(4)
			ui.Text(c, "· 候选框应贴着文本光标，而不是窗口左上角。\n"+
				"· 上屏的字不能丢，也不能重复。\n"+
				"· 组字过程中按 Esc 取消，不应留下半截拼音。").
				FontSize(12).Wrap().TextColor(t.TextMuted)
		})

		ui.Column(c).Grow(1).Gap(8).Children(func() {
			ui.Text(c, "代码编辑器 (ui/editor)").Bold()
			ui.Box(c).Grow(1).Radius(8).Border(1, t.Border).Children(func() {
				a.ime.editor.SoftWrap = false
				editor.View(c, a.ime.editor).Grow(1).FillWidth()
			})
			a.note(c, "buffer %d lines · modified %v · %s",
				a.ime.editor.Buffer.LineCount(), a.ime.editor.Buffer.Modified(), a.runes(a.ime.multiline))
			ui.Text(c, "编辑器里同样输入中文，检查候选框、撤销与 Tab 缩进。").
				FontSize(12).Wrap().TextColor(t.TextMuted)
		})
	})
}
