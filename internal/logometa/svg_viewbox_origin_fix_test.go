package logometa

import (
	"image"
	"math"
	"testing"
)

// drawnBox returns the bounds of the pixels at least as opaque as a visible
// logo, or nil when the raster holds nothing.
func drawnBox(img image.Image) [4]int {
	b := img.Bounds()
	box := [4]int{-1, -1, -1, -1}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a < visibleAlpha*257 {
				continue
			}
			if box[0] < 0 || x < box[0] {
				box[0] = x
			}
			if box[1] < 0 || y < box[1] {
				box[1] = y
			}
			if x > box[2] {
				box[2] = x
			}
			if y > box[3] {
				box[3] = y
			}
		}
	}
	if box[0] < 0 {
		return [4]int{}
	}
	return box
}

// A logo exported with a viewBox whose origin is not 0 (min-x/min-y != 0) is
// common: its drawing is written in the same coordinate range as the viewBox.
// The whole viewBox has to land on the raster, so the rect of a logo whose
// viewBox starts at 100,100 is measured where it is drawn and not outside the
// raster. oksvg's SetTarget composes the translation *after* the scale in
// rasterx' order, which leaves the origin shift unscaled and pushes the
// drawing out of the raster: Analyze then sees a transparent image and reports
// no colour and no halo for a dark logo.
func TestSVGNonZeroViewBoxOriginOnCanvas(t *testing.T) {
	const svgNS = `<svg xmlns="http://www.w3.org/2000/svg"`
	cases := []struct {
		name string
		svg  string
		// Where the rect lands on the 512x512 raster:
		// (x-minX)*scale, (y-minY)*scale … up to (x+w-minX)*scale, (y+h-minY)*scale.
		box   [4]int
		cover float32 // share of the raster area the rect covers
	}{
		{
			name:  "positive origin",
			svg:   svgNS + ` viewBox="100 100 50 50"><rect x="105" y="105" width="40" height="40" fill="#000"/></svg>`,
			box:   [4]int{51, 51, 460, 460},
			cover: 0.64, // 40/50 on each side
		},
		{
			name:  "negative origin",
			svg:   svgNS + ` viewBox="-50 -50 100 100"><rect x="-45" y="-45" width="40" height="40" fill="#000"/></svg>`,
			box:   [4]int{26, 26, 229, 229},
			cover: 0.16, // 40/100 on each side
		},
		{
			name:  "mixed origin",
			svg:   svgNS + ` viewBox="-20 30 60 60"><rect x="0" y="40" width="30" height="20" fill="#000"/></svg>`,
			box:   [4]int{171, 85, 426, 255},
			cover: 0.5 * 20.0 / 60.0,
		},
		{
			// An origin at 0 is unaffected by the fix and must stay as it is.
			name:  "zero origin",
			svg:   svgNS + ` viewBox="0 0 50 50"><rect x="5" y="5" width="40" height="40" fill="#000"/></svg>`,
			box:   [4]int{51, 51, 460, 460},
			cover: 0.64,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img, err := decode([]byte(c.svg))
			if err != nil {
				t.Fatal(err)
			}
			if b := img.Bounds(); b.Dx() != svgRasterPx || b.Dy() != svgRasterPx {
				t.Fatalf("raster %dx%d, want %dx%d", b.Dx(), b.Dy(), svgRasterPx, svgRasterPx)
			}
			got := drawnBox(img)
			if got[0] < 0 {
				t.Fatal("logo measured as fully transparent: nothing was drawn on the raster")
			}
			want := c.box
			var d int
			for i := range want {
				d = max(d, int(math.Abs(float64(got[i]-want[i]))))
			}
			if d > 3 {
				t.Errorf("drawn box (%d,%d)-(%d,%d), want ~(%d,%d)-(%d,%d): the viewBox origin is not applied",
					got[0], got[1], got[2], got[3], want[0], want[1], want[2], want[3])
			}
			m := Analyze(img)
			if m.Color != 0x000000 {
				t.Errorf("colour %06x, want 000000", m.Color)
			}
			if cov := float64(m.Coverage); math.Abs(cov-float64(c.cover)) > 0.03 {
				t.Errorf("coverage %v, want ~%v", cov, c.cover)
			}
			if m.Halo != "light" {
				t.Errorf("halo %q, want %q (a black logo on a transparent background)", m.Halo, "light")
			}
		})
	}
}
