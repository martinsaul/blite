// Package vhashtest makes test pictures for frame fingerprinting.
package vhashtest

import (
	"image"
	"image/color"
	"math/rand/v2"
)

// Screen returns a screen-like test picture: a desktop with windows, title
// bars and lines of "text", different for each seed.
func Screen(w, h int, seed uint64) *image.RGBA {
	r := rand.New(rand.NewPCG(seed, 1))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fill := func(x0, y0, x1, y1 int, c color.RGBA) {
		for y := max(y0, 0); y < min(y1, h); y++ {
			for x := max(x0, 0); x < min(x1, w); x++ {
				img.SetRGBA(x, y, c)
			}
		}
	}
	rc := func() color.RGBA { return color.RGBA{uint8(r.IntN(256)), uint8(r.IntN(256)), uint8(r.IntN(256)), 255} }
	fill(0, 0, w, h, rc())
	for range 3 + r.IntN(4) {
		x0, y0 := r.IntN(w*3/4), r.IntN(h*3/4)
		x1, y1 := x0+w/6+r.IntN(w/2), y0+h/6+r.IntN(h/2)
		fill(x0, y0, x1, y1, color.RGBA{240, 240, 240, 255})
		fill(x0, y0, x1, y0+h/30, rc())
		for ty := y0 + h/20; ty < y1-h/60; ty += h / 40 {
			fill(x0+w/60, ty, x0+w/60+r.IntN(max(x1-x0-w/30, 1)), ty+h/120+1, color.RGBA{30, 30, 30, 255})
		}
	}
	return img
}

// I420 converts img to an I420 frame (neutral chroma: fingerprints only
// look at luma).
func I420(img *image.RGBA) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	f := make([]byte, w*h*3/2)
	for y := range h {
		for x := range w {
			c := img.RGBAAt(b.Min.X+x, b.Min.Y+y)
			f[y*w+x], _, _ = color.RGBToYCbCr(c.R, c.G, c.B)
		}
	}
	for i := w * h; i < len(f); i++ {
		f[i] = 128
	}
	return f
}
