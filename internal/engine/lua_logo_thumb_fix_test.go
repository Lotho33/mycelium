package engine

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"runtime/debug"
	"testing"
)

// solidLogo is a flat-colour PNG of the given size: the smallest source that
// still passes both analyze_logo guards (maxLogoImageBytes on the body,
// maxLogoImagePixels on the declared size) while having an extreme aspect
// ratio, which is what the thumbnail sizing reads.
func solidLogo(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.NRGBA{R: 200, G: 40, B: 40, A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// allocDelta runs fn with the GC parked so nothing it allocated is reclaimed
// mid-measure, and returns the bytes it allocated.
func allocDelta(fn func()) uint64 {
	old := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(old)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestFixAnalyzeLogoThumbnailIsBounded feeds analyze_logo a 1x20000 solid PNG:
// 197 bytes, 20 000 declared pixels, so both guards accept it. The luminance
// sample must stay at the 32x32 thumbnail its comment describes — sizing its
// height by the source aspect ratio turns it into 32x640000 and allocates
// hundreds of MB for one call, reachable from any plugin that fetches an
// upstream URL.
func TestFixAnalyzeLogoThumbnailIsBounded(t *testing.T) {
	raw := solidLogo(1, 20000)
	if len(raw) > maxLogoImageBytes {
		t.Fatalf("fixture is %d bytes, over the %d byte guard: it would not reach the thumbnail", len(raw), maxLogoImageBytes)
	}
	cfg, _, cerr := image.DecodeConfig(bytes.NewReader(raw))
	if cerr != nil {
		t.Fatalf("fixture config: %v", cerr)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxLogoImagePixels {
		t.Fatalf("fixture is %dx%d, over the %d pixel guard", cfg.Width, cfg.Height, maxLogoImagePixels)
	}

	// Control arm: the same bytes decoded and nothing else. The budget is this
	// plus the thumbnail, so a bound measured here is a bound on the fixture.
	decodeOnly := allocDelta(func() {
		if _, _, err := image.Decode(bytes.NewReader(raw)); err != nil {
			t.Fatalf("decode: %v", err)
		}
	})

	used := allocDelta(func() {
		if _, err := analyzeLogo(func(string) ([]byte, error) { return raw, nil }, "http://upstream/logo.png"); err != nil {
			t.Fatalf("analyzeLogo: %v", err)
		}
	})
	// 4x the decoded image: enough slack for the sampler loops, small enough
	// that an aspect-driven thumbnail (700 MB) cannot pass.
	if budget := 4 * decodeOnly; used > budget {
		t.Errorf("analyzeLogo allocated %d bytes for a %d byte %dx%d image (decoded-only arm: %d, budget %d)",
			used, len(raw), cfg.Width, cfg.Height, decodeOnly, budget)
	}
	t.Logf("1x%d: %d bytes for a %d byte source, decoded-only %d", 20000, used, len(raw), decodeOnly)
}

// TestFixAnalyzeLogoNormalizedSizeHasNoZeroDimension checks both branches of
// the normalized size: 800px wide with the height capped at 200px, and the
// width recomputed in the capped branch. Either can round to 0 at an extreme
// aspect ratio, and 0 is what the client is handed to size the badge.
func TestFixAnalyzeLogoNormalizedSizeHasNoZeroDimension(t *testing.T) {
	for _, tc := range []struct{ w, h int }{{1, 20000}, {20000, 1}} {
		raw := solidLogo(tc.w, tc.h)
		info, err := analyzeLogo(func(string) ([]byte, error) { return raw, nil }, "http://upstream/logo.png")
		if err != nil {
			t.Fatalf("%dx%d: %v", tc.w, tc.h, err)
		}
		if info.normW < 1 || info.normH < 1 {
			t.Errorf("%dx%d: reported norm_w=%d norm_h=%d", tc.w, tc.h, info.normW, info.normH)
		}
	}
}
