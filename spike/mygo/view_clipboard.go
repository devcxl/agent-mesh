package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// clipboardView checks binary clipboard image paste. MyGo v0.11.1 reads PNG
// with Clipboard.ReadImage; the fallback is the file picker, which always
// works, or pasting nothing when the desktop copy holds only a path.
func (a *app) clipboardView(c *ui.Context) {
	t := c.Theme()
	c.OnWindowShortcut(pasteMods(), ui.KeyV, a.pasteImage)
	a.pageHeader(c, "5 · 剪贴板图片 / Clipboard image", "截图后按 Cmd/Ctrl+V 或点 Paste image。应显示 PNG 字节数、像素尺寸与预览。"+
		"若剪贴板只有图片文件路径（某些文件管理器），或 ReadImage 返回空，改用 Choose file… 选择 PNG/JPG/GIF/WebP/BMP/SVG。"+
		"二进制剪贴板不受支持时，这就是降级路径，请在 RESULTS.md 记录。")

	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		if ui.PrimaryButton(c, "Paste image ("+pasteLabel()+"+V)").Clicked() {
			a.pasteImage()
		}
		if ui.Button(c, "Choose file…").Clicked() {
			a.pickImage()
		}
		if a.clip.data != nil {
			if ui.Button(c, "Write PNG back").Clicked() {
				if err := mygo.Clipboard.WriteImage(a.clip.data); err != nil {
					a.clip.status = "WriteImage: " + err.Error()
				} else {
					a.clip.status = fmt.Sprintf("wrote %d PNG bytes to the clipboard", len(a.clip.data))
				}
			}
		}
		ui.Box(c).Grow(1)
		a.note(c, "%s", a.clip.status)
	})

	ui.Row(c).Grow(1).Gap(16).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c).Grow(2).Gap(8).Children(func() {
			ui.Text(c, "预览 / Preview").Bold()
			ui.Box(c).Grow(1).FillWidth().Radius(8).Border(1, t.Border).Background(t.Surface).Children(func() {
				if a.clip.src == nil {
					ui.Text(c, "No image yet.").TextColor(t.TextMuted).Margin(ui.Auto)
					return
				}
				ui.Image(c, a.clip.src).MaxWidth(760).MaxHeight(480).Margin(ui.Auto)
			})
		})
		ui.Column(c).Width(320).Gap(8).Children(func() {
			ui.Text(c, "详情 / Details").Bold()
			a.detailRow(c, "source", a.clip.kind)
			a.detailRow(c, "bytes", fmt.Sprintf("%d", len(a.clip.data)))
			a.detailRow(c, "size", fmt.Sprintf("%.0f × %.0f DIP", a.clip.w, a.clip.h))
			a.detailRow(c, "read", "mygo.Clipboard.ReadImage() []byte (PNG)")
			ui.Divider(c)
			ui.Text(c, "降级路径：Dialog.Open 选择文件后 os.ReadFile + ui.DecodeImage。").
				FontSize(12).Wrap().TextColor(t.TextMuted)
			ui.Text(c, "Drag & drop 未在此页实现；MyGo v0.11.1 的 DropData 需要 transfer.DropOptions，可另作烟雾测试。").
				FontSize(12).Wrap().TextColor(t.TextMuted)
		})
	})
}

func (a *app) detailRow(c *ui.Context, key, value string) {
	t := c.Theme()
	ui.Row(c).Gap(8).Children(func() {
		ui.Text(c, key).Width(64).FontSize(12).TextColor(t.TextMuted)
		ui.Text(c, value).FontSize(12).Wrap()
	})
}

// pasteImage reads the clipboard's PNG. It runs on the main thread: a button
// click or a window shortcut handler.
func (a *app) pasteImage() {
	data := mygo.Clipboard.ReadImage()
	if len(data) == 0 {
		a.clip.status = "no image on the clipboard (ReadImage returned nil)"
		a.clip.src, a.clip.data, a.clip.kind = nil, nil, ""
		return
	}
	a.setImage(data, "clipboard (PNG)")
}

// pickImage is the fallback when the clipboard holds no image.
func (a *app) pickImage() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title:  "Choose an image",
		Parent: a.win,
		Filters: []mygo.FileFilter{{
			Name:       "Images",
			Extensions: []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "svg"},
			MIMETypes:  []string{"image/*"},
		}},
	})
	if err != nil {
		a.clip.status = "Dialog.Open: " + err.Error()
		return
	}
	if len(paths) == 0 {
		a.clip.status = "file picker canceled"
		return
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		a.clip.status = "read file: " + err.Error()
		return
	}
	a.setImage(data, "file "+filepath.Base(paths[0]))
}

func (a *app) setImage(data []byte, kind string) {
	src, err := ui.DecodeImage(data)
	if err != nil {
		a.clip.data = data
		a.clip.src = nil
		a.clip.kind = kind
		a.clip.status = fmt.Sprintf("%d bytes, not decodable: %v", len(data), err)
		return
	}
	w, h := ui.ImageSize(src)
	a.clip.data = data
	a.clip.src = src
	a.clip.kind = kind
	a.clip.w, a.clip.h = w, h
	if len(data) < 1024 {
		a.clip.status = fmt.Sprintf("%d bytes · %.0f×%.0f · %s", len(data), w, h, kind)
		return
	}
	a.clip.status = fmt.Sprintf("%.1f KiB · %.0f×%.0f · %s", float64(len(data))/1024, w, h, kind)
}

func pasteMods() ui.Modifiers {
	if runtime.GOOS == "darwin" {
		return ui.Super
	}
	return ui.Ctrl
}

func pasteLabel() string {
	if runtime.GOOS == "darwin" {
		return "Cmd"
	}
	return "Ctrl"
}
