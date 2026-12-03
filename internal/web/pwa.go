package web

import (
	"bytes"
	_ "embed"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"
)

// Manifest is the web app manifest (Add to Home Screen).
//
//go:embed manifest.webmanifest
var Manifest []byte

// ServiceWorker shows push notifications; it does not cache anything.
//
//go:embed sw.js
var ServiceWorker []byte

// PushJS is the page's notifications control (loaded by index.html).
//
//go:embed push.js
var PushJS []byte

var (
	iconMu    sync.Mutex
	iconCache = map[int][]byte{}
)

// Icon is the app icon as a size x size PNG: a "U" with the green status dot as its
// period, on the dark page background. Full bleed, so it also works as a maskable icon.
func Icon(size int) []byte {
	iconMu.Lock()
	defer iconMu.Unlock()
	if b, ok := iconCache[size]; ok {
		return b
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, drawIcon(size))
	iconCache[size] = buf.Bytes()
	return buf.Bytes()
}

func drawIcon(size int) image.Image {
	bg := color.RGBA{0x14, 0x14, 0x13, 0xff}
	fg := color.RGBA{0xec, 0xec, 0xe8, 0xff}
	dot := color.RGBA{0x6c, 0xc5, 0x8b, 0xff}
	const (
		lx, rx, top, cy, r, w = 0.27, 0.59, 0.30, 0.56, 0.16, 0.055 // U: stems, bowl, half stroke
		dx, dy, dr            = 0.715, 0.715, 0.06                  // the dot
	)
	seg := func(px, py, x, y0, y1 float64) float64 { // distance to a vertical segment
		y := math.Max(y0, math.Min(y1, py))
		return math.Hypot(px-x, py-y)
	}
	inU := func(px, py float64) bool {
		d := math.Min(seg(px, py, lx, top, cy), seg(px, py, rx, top, cy))
		if py >= cy {
			d = math.Min(d, math.Abs(math.Hypot(px-(lx+rx)/2, py-cy)-r))
		}
		return d <= w
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	const ss = 4 // supersampling for smooth edges
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var nf, nd float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					px := (float64(x) + (float64(sx)+.5)/ss) / float64(size)
					py := (float64(y) + (float64(sy)+.5)/ss) / float64(size)
					switch {
					case inU(px, py):
						nf++
					case math.Hypot(px-dx, py-dy) <= dr:
						nd++
					}
				}
			}
			nf, nd = nf/(ss*ss), nd/(ss*ss)
			mix := func(b, f, d uint8) uint8 {
				return uint8(math.Round(float64(b)*(1-nf-nd) + float64(f)*nf + float64(d)*nd))
			}
			img.SetRGBA(x, y, color.RGBA{mix(bg.R, fg.R, dot.R), mix(bg.G, fg.G, dot.G), mix(bg.B, fg.B, dot.B), 0xff})
		}
	}
	return img
}
