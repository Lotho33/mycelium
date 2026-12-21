package logometa

import (
	"image"
	"image/color"
	"runtime"
	"testing"
)

// banner is a w×h transparent image with an opaque white band covering the
// middle third of its height.
func banner(w, h int) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := h / 3; y < 2*h/3; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{255, 255, 255, 255})
		}
	}
	return img
}

// halfTone is a fully opaque w×h image: white on the top half, black below.
func halfTone(w, h int) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		c := color.NRGBA{0, 0, 0, 255}
		if y < h/2 {
			c = color.NRGBA{255, 255, 255, 255}
		}
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

// A tall-but-narrow logo (its width alone stays under sampleWidth) must still
// be downscaled: Analyze allocates on the sample, not on w*h.
func TestAnalyzeScalesLongestSide(t *testing.T) {
	img := banner(100, 160000) // 16 M pixels: accepted by the pixel cap

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	m := Analyze(img)
	runtime.ReadMemStats(&after)

	if m.W != 100 || m.H != 160000 {
		t.Errorf("reported size %dx%d, want 100x160000", m.W, m.H)
	}
	// Sampled on the longest side this is 100x160; an unscaled run would
	// allocate the 64 MiB RGBA copy plus a 128 MiB luminance slice.
	const budget = 8 << 20
	if got := after.TotalAlloc - before.TotalAlloc; got > budget {
		t.Errorf("Analyze(100x160000) allocated %d MiB, want <= %d MiB (source not downscaled)",
			(got+(1<<20)-1)/(1<<20), budget>>20)
	}
}

// Downscaling on the longest side leaves ordinary (wide) logos alone: 320x80
// is still sampled at 160x40, keeping both halves and the full coverage.
func TestAnalyzeWideLogoUnchanged(t *testing.T) {
	m := Analyze(halfTone(320, 80))
	if m.W != 320 || m.H != 80 {
		t.Fatalf("reported size %dx%d, want 320x80", m.W, m.H)
	}
	if m.Coverage != 1 {
		t.Errorf("coverage %v, want 1 (sample 160x40)", m.Coverage)
	}
	if m.High != 1 || m.Low != 0 {
		t.Errorf("high/low %v/%v, want 1/0", m.High, m.Low)
	}
	if m.DarkShare < 0.45 || m.DarkShare > 0.55 {
		t.Errorf("dark share %v, want ~0.5", m.DarkShare)
	}
}
