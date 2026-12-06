package vhash

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	"blite/internal/vhash/vhashtest"
)

// scale is a nearest-neighbour resize.
func scale(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			// average 2x2 source pixels, roughly what a scaler does
			var r, g, bl int
			for _, d := range [][2]int{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
				sx := min(b.Min.X+x*b.Dx()/w+d[0], b.Max.X-1)
				sy := min(b.Min.Y+y*b.Dy()/h+d[1], b.Max.Y-1)
				c := src.(*image.RGBA).RGBAAt(sx, sy)
				r, g, bl = r+int(c.R), g+int(c.G), bl+int(c.B)
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / 4), uint8(g / 4), uint8(bl / 4), 255})
		}
	}
	return dst
}

func reencode(t *testing.T, img image.Image, q int) image.Image {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
		t.Fatal(err)
	}
	out, err := jpeg.Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A picture scaled down and re-encoded at low quality (JPEG standing in for
// a relay's re-encode; the media package checks real x264) stays within
// Match of the original; other pictures almost never do.
func TestHashSurvivesReencode(t *testing.T) {
	const n = 40
	var others [n]uint64
	for i := range others {
		others[i] = Image(vhashtest.Screen(640, 360, uint64(i)))
	}
	var same, diff [65]int
	worst, close, pairs := 0, 0, 0
	for seed := range uint64(n) {
		orig := vhashtest.Screen(1280, 720, seed)
		h := Image(orig)
		for _, sz := range [][2]int{{1280, 720}, {640, 360}, {426, 240}} {
			d := Distance(h, Image(reencode(t, scale(orig, sz[0], sz[1]), 15)))
			worst = max(worst, d)
			same[d]++
		}
		for i, o := range others {
			if uint64(i) != seed {
				d := Distance(h, o)
				diff[d]++
				pairs++
				if d <= Match {
					close++
				}
			}
		}
	}
	t.Logf("bits apart, same picture: %v\ndifferent: %v", same, diff)
	if worst > Match {
		t.Errorf("re-encoded picture %d bits apart, Match is %d", worst, Match)
	}
	if close*50 > pairs {
		t.Errorf("%d of %d different pictures within Match", close, pairs)
	}
}

// Luma on a YCbCr's Y plane is the same as Image.
func TestLumaMatchesImage(t *testing.T) {
	img := vhashtest.Screen(320, 180, 7)
	yc := image.NewYCbCr(img.Bounds(), image.YCbCrSubsampleRatio420)
	for y := range 180 {
		for x := range 320 {
			c := img.RGBAAt(x, y)
			yy, _, _ := color.RGBToYCbCr(c.R, c.G, c.B)
			yc.Y[y*yc.YStride+x] = yy
		}
	}
	if d := Distance(Image(img), Image(yc)); d > 2 {
		t.Fatalf("luma and RGB hashes %d bits apart", d)
	}
	if Luma(nil, 4, 4, 4) != 0 {
		t.Fatal("tiny frame hashed")
	}
}

func BenchmarkLuma1080(b *testing.B) {
	y := make([]byte, 1920*1080)
	for i := range y {
		y[i] = byte(i * 7)
	}
	for b.Loop() {
		Luma(y, 1920, 1080, 1920)
	}
}
