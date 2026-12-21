package logometa

import (
	"context"
	"image"
	"testing"
)

// hostileSVG declares a viewBox so big that svgRasterPx*vh overflows float64:
// the raster side becomes +Inf, int(+Inf) is a negative dimension and
// image.NewRGBA panics.
const hostileSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1e308 1e308"><rect width="1" height="1" fill="#000"/></svg>`

// A hostile viewBox is refused, not rasterized into a panic.
func TestFixHostileSVGViewBoxRefused(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("decode() panic: %v", r)
		}
	}()
	if _, err := decode([]byte(hostileSVG)); err == nil {
		t.Error("hostile viewBox measured")
	} else {
		t.Logf("hostile viewBox refused: %v", err)
	}
	// A wide but legitimate viewBox is still measured.
	img, err := decode([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1000000 250000"/>`))
	if err != nil {
		t.Fatalf("wide viewBox refused: %v", err)
	}
	if b := img.Bounds(); b.Dx() != svgRasterPx || b.Dy() != svgRasterPx/4 {
		t.Errorf("raster %dx%d, want %dx%d", b.Dx(), b.Dy(), svgRasterPx, svgRasterPx/4)
	}
}

// A measurement that panics must not kill the worker goroutine (SafeGo does not
// restart it: the whole queue would stall) nor leave the URL pending (enqueue
// would drop it for good).
func TestFixMeasurementPanicDoesNotKillWorkers(t *testing.T) {
	start()
	mu.Lock()
	entries = map[string]*entry{}
	pending = map[string]bool{}
	mu.Unlock()

	const (
		a      = "https://example.com/a.svg"
		b      = "https://example.com/b.svg"
		benign = "https://example.com/ok.png"
	)
	fetch = func(_ context.Context, u string) (image.Image, error) {
		if u == a || u == b {
			panic("image: NewRGBA Rectangle has huge or negative dimensions")
		}
		return logo(black, black, 1), nil
	}
	defer func() { fetch = fetchImage }()

	Lookup(a)
	Lookup(b)
	// Both panicking URLs leave the queue.
	waitFor(t, func() bool {
		mu.RLock()
		defer mu.RUnlock()
		return !pending[a] && !pending[b]
	})
	// The workers are still alive: a later logo is measured.
	Lookup(benign)
	waitFor(t, func() bool { _, ok := Lookup(benign); return ok })
}
