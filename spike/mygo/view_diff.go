package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// diffView checks a synthetic 5,000-line diff: collapsed hunks, keyword
// highlighting and scrolling. It uses MyGo's own diff viewer, which lays the
// diff out virtually and groups unchanged lines around each change.
func (a *app) diffView(c *ui.Context) {
	t := c.Theme()
	d := a.diff
	a.pageHeader(c, "3 · 大 Diff / Large diff", "5,000 行 Go 文本、60 处修改。滚动全文、点分隔条展开单个 hunk、用 Collapse all 全部折叠、"+
		"用 Next change 跳到下一处。修改块应有语法高亮与 +/- 标记；滚动与折叠不应卡顿。Regenerate 会用新的随机种子重建一对文本。")

	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Segmented(c, &a.diffLayout, "Unified", "Split")
		if a.diffLayout == 1 {
			d.Layout = editor.DiffSplit
		} else {
			d.Layout = editor.DiffUnified
		}
		if ui.Button(c, "Collapse all").Clicked() {
			d.CollapseAll()
		}
		if ui.Button(c, "Expand all").Clicked() {
			d.ExpandAll()
		}
		if ui.Button(c, "Next change").Clicked() {
			hunks := len(d.Hunks())
			if hunks > 0 {
				a.diffHunk = (a.diffHunk + 1) % hunks
				d.GoToHunk(a.diffHunk)
			}
		}
		if ui.PrimaryButton(c, "Regenerate").Clicked() {
			a.regenerateDiff()
		}
		ui.Box(c).Grow(1)
		a.diffStatus(c)
	})

	ui.Box(c).Grow(1).FillWidth().Radius(8).Border(1, t.Border).Children(func() {
		editor.DiffView(c, d).Grow(1).FillWidth()
	})
}

func (a *app) diffStatus(c *ui.Context) {
	d := a.diff
	if d.Comparing() {
		ui.Spinner(c)
		a.note(c, "comparing the texts…")
		return
	}
	added, deleted := d.Stats()
	a.note(c, "%d hunks · +%d −%d · seed %d (%d edits)",
		len(d.Hunks()), added, deleted, a.diffSeed, a.diffChanged)
}

func (a *app) regenerateDiff() {
	a.diffSeed++
	layout := a.diff.Layout
	a.diff = a.newDiffState(a.diffSeed, layout)
	a.diffHunk = 0
}
