// Package platform isolates the desktop application from the MyGo API.
//
// Every call into github.com/egoist/mygo goes through this package so that a
// MyGo upgrade only has to be reconciled here. Views and application state
// never import MyGo directly.
package platform

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
)

// Scheme is the URL scheme the desktop application registers for deep links.
const Scheme = "agentmesh"

// ErrUnsupported reports that the running platform cannot provide the
// requested capability. Callers should fall back to a plain Go implementation
// that they own.
var ErrUnsupported = errors.New("desktop platform: capability unsupported")

// trayIconPNG is a small neutral dot drawn at startup so that the tray works
// without shipping a binary asset. The generated icon is intentionally
// monochrome; macOS and Windows tint template icons themselves.
func trayIconPNG() []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	ink := color.NRGBA{R: 0x2f, G: 0x6f, B: 0xed, A: 0xff}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) - 15.5
			dy := float64(y) - 15.5
			if dx*dx+dy*dy <= 11*11 {
				img.SetNRGBA(x, y, ink)
			}
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
