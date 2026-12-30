package logometa

import (
	"image"
	"image/color"
	"testing"
)

// wordmark is a 512×160 transparent logo: an opaque band split into three
// coloured blocks, the shape a plugin's logo_url usually has.
func wordmark() image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, 512, 160))
	blocks := []color.NRGBA{
		{250, 210, 40, 255},
		{110, 10, 10, 255},
		{255, 255, 255, 255},
	}
	for y := 40; y < 120; y++ {
		for x := 0; x < 512; x++ {
			k := 2
			switch {
			case x < 200:
				k = 0
			case x < 400:
				k = 1
			}
			img.Set(x, y, blocks[k])
		}
	}
	return img
}

// Analyze resamples every logo onto a 160 px sample. golang.org/x/image/draw
// has a typed fast path only for a *image.RGBA destination: scaling into an
// *image.NRGBA falls back to the generic per-pixel scaler (impl.go, the
// default branch of the Src switch), which allocates around it per pixel read
// — ~16,000 objects for a 512×160 wordmark instead of the handful the sample
// itself costs.
func TestAnalyzeResampleUsesTheTypedScaler(t *testing.T) {
	img := wordmark()
	got := testing.AllocsPerRun(20, func() { Analyze(img) })
	// The 160×50 sample, its luminance slice and the histogram are a few
	// hundred allocations; the generic scaler is two orders of magnitude more.
	const budget = 2000
	if got > budget {
		t.Errorf("Analyze(512×160) = %.0f allocations, want <= %d (generic x/image/draw scaler)", got, budget)
	}
}

// The sample is premultiplied, so Analyze reads its channels back as straight
// alpha: a logo drawn at partial opacity measures like the same logo drawn
// opaque, not like its colour multiplied down by the alpha.
func TestAnalyzePartialOpacityIsUnpremultiplied(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 400, 100))
	for y := 20; y < 80; y++ {
		for x := 0; x < 400; x++ {
			img.Set(x, y, color.NRGBA{110, 10, 10, 160})
		}
	}
	m := Analyze(img)
	// Premultiplying without unpremultiplying would report (68,6,6): the
	// alpha of a visible pixel is >= visibleAlpha, never near 255. The
	// 8-bit round trip through the premultiplied sample costs at most a couple
	// of units per channel.
	r, g, b := m.Color>>16, (m.Color>>8)&0xff, m.Color&0xff
	for _, d := range [][2]int{{int(r) - 110, 3}, {int(g) - 10, 3}, {int(b) - 10, 3}} {
		if d[0] < -d[1] || d[0] > d[1] {
			t.Errorf("colour %06x, want ~6e0a0a (not premultiplied)", m.Color)
			break
		}
	}
	if m.Halo != "light" {
		t.Errorf("halo %q, want light (a dark logo on transparency)", m.Halo)
	}
}
