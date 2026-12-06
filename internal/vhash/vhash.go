// Package vhash fingerprints video frames: a 64-bit difference hash (dHash)
// of a 9x8 grayscale downscale. It survives re-encoding and scaling, so a
// viewer can check frames that came through a relay against the hashes the
// source took of what it sent.
package vhash

import (
	"image"
	"math/bits"
)

// Match is the most bits two hashes of the same picture may differ by after
// a relay scales and re-encodes it (calibrated in the tests: re-encodes
// differ by up to 6, different screens by 18 on average, rarely by 8 or
// less, so a single sample proves little; look at several).
const Match = 8

// deadZone is how much brighter (in 1/16 luma levels) a cell must be than
// its right neighbour to set its bit, so flat areas, common on screens,
// don't flip bits on coding noise.
const deadZone = 3 * 16

// cellSamples is about how many pixels per cell side are averaged: enough
// to wash out coding noise, few enough to stay cheap on a full-size frame.
const cellSamples = 32

// Luma hashes an 8-bit luma (or gray) plane of w x h pixels, stride bytes
// per row. It is 0 for frames smaller than 9x8.
func Luma(y []byte, w, h, stride int) uint64 {
	if w < 9 || h < 8 || len(y) < (h-1)*stride+w {
		return 0
	}
	var cell [8][9]int
	sx, sy := max(1, w/9/cellSamples), max(1, h/8/cellSamples)
	for cy := range 8 {
		y0, y1 := cy*h/8, (cy+1)*h/8
		for cx := range 9 {
			x0, x1 := cx*w/9, (cx+1)*w/9
			sum, n := 0, 0
			for yy := y0; yy < y1; yy += sy {
				row := y[yy*stride+x0 : yy*stride+x1]
				for x := 0; x < len(row); x += sx {
					sum += int(row[x])
					n++
				}
			}
			cell[cy][cx] = sum * 16 / max(n, 1)
		}
	}
	return bitsOf(&cell)
}

// Image hashes img's luma.
func Image(img image.Image) uint64 {
	b := img.Bounds()
	switch m := img.(type) {
	case *image.YCbCr:
		return Luma(m.Y[m.YOffset(b.Min.X, b.Min.Y):], b.Dx(), b.Dy(), m.YStride)
	case *image.Gray:
		o := m.PixOffset(b.Min.X, b.Min.Y)
		return Luma(m.Pix[o:], b.Dx(), b.Dy(), m.PixOffset(b.Min.X, b.Min.Y+1)-o)
	case *image.RGBA:
		o := m.PixOffset(b.Min.X, b.Min.Y)
		pix, st := m.Pix[o:], m.PixOffset(b.Min.X, b.Min.Y+1)-o // the row step
		return hash(b.Dx(), b.Dy(), func(x, y int) int {
			p := pix[y*st+4*x:]
			return luma(int(p[0]), int(p[1]), int(p[2]))
		})
	case *image.NRGBA:
		o := m.PixOffset(b.Min.X, b.Min.Y)
		pix, st := m.Pix[o:], m.PixOffset(b.Min.X, b.Min.Y+1)-o
		return hash(b.Dx(), b.Dy(), func(x, y int) int {
			p := pix[y*st+4*x:]
			return luma(int(p[0]), int(p[1]), int(p[2]))
		})
	}
	return hash(b.Dx(), b.Dy(), func(x, y int) int {
		r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
		return luma(int(r>>8), int(g>>8), int(bl>>8))
	})
}

// luma is BT.601 luma, as the encoders use.
func luma(r, g, b int) int { return (299*r + 587*g + 114*b) / 1000 }

// hash is Luma for pictures read pixel by pixel.
func hash(w, h int, at func(x, y int) int) uint64 {
	if w < 9 || h < 8 {
		return 0
	}
	var cell [8][9]int
	sx, sy := max(1, w/9/cellSamples), max(1, h/8/cellSamples)
	for cy := range 8 {
		y0, y1 := cy*h/8, (cy+1)*h/8
		for cx := range 9 {
			x0, x1 := cx*w/9, (cx+1)*w/9
			sum, n := 0, 0
			for y := y0; y < y1; y += sy {
				for x := x0; x < x1; x += sx {
					sum += at(x, y)
					n++
				}
			}
			cell[cy][cx] = sum * 16 / max(n, 1)
		}
	}
	return bitsOf(&cell)
}

// bitsOf sets a bit per horizontally adjacent pair of cells whose left
// cell is clearly brighter.
func bitsOf(cell *[8][9]int) uint64 {
	var v uint64
	for cy := range 8 {
		for cx := range 8 {
			v <<= 1
			if cell[cy][cx] > cell[cy][cx+1]+deadZone {
				v |= 1
			}
		}
	}
	return v
}

// Distance is the number of bits a and b differ in.
func Distance(a, b uint64) int { return bits.OnesCount64(a ^ b) }
