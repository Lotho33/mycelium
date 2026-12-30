package logometa

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// shapesSVG: a "sheet" document, simple shapes and no complex path — the shape
// count is the only thing it has. Every check in the package lets it through:
// its bytes are under maxSVGBytes, the viewBox is far under maxSVGSide, there
// is no <use> and no <style> to bound, and a rect flattens into 4 segments, so
// 11,763 of them are 47k against maxSVGPathLines. What they cost is a blend of
// the whole raster each (rasterx hands the destination bounds to the vector
// rasterizer, not the extent of the path): ~0.8 ms per shape on a 512x256
// raster, ~12 s of CPU for the reported document, with workers = 2 sitting in
// the raster and fetchTimeout expired on the download long before.
func shapesSVG(shapes int) []byte {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1000 500">`)
	for i := 0; i < shapes; i++ {
		fmt.Fprintf(&b, `<rect x="%d" y="%d" width="500" height="250" fill="#%06x"/>`,
			(i*13)%500, (i*7)%250, (i*2654435761)%0xffffff)
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

// A document made of more shapes than the raster can afford is refused instead
// of drawn shape by shape, and a logo with far more shapes than a real one is
// still measured.
func TestFixSVGDrawCostCannotStallWorkers(t *testing.T) {
	// The reported document: ~0.7 MB of simple shapes, past every check in the
	// package. Refusing it stops at the pixel budget (~0.4 s of drawing), which
	// is what a worker may spend; drawing all of it took 12 s.
	const bound = 10 * time.Second
	for _, c := range []struct {
		name    string
		svg     []byte
		wantErr bool
	}{
		{"reported-sheet", shapesSVG(11763), true},
		{"dense-but-a-logo", shapesSVG(300), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if len(c.svg) > maxSVGBytes {
				t.Fatalf("%d-byte svg over the byte cap, the case is not the reported one", len(c.svg))
			}
			start := time.Now()
			img, err := decode(c.svg)
			elapsed := time.Since(start)
			switch {
			case c.wantErr && err == nil:
				t.Errorf("%d-byte svg drawn in %v, want it refused", len(c.svg), elapsed)
			case c.wantErr && errors.Is(err, errUnsupported):
				t.Errorf("refused as %v, want a draw-cost error", err)
			case c.wantErr:
				if elapsed > bound {
					t.Errorf("refusal took %v, want under %v", elapsed, bound)
				}
				t.Logf("refused in %v: %v", elapsed, err)
			case err != nil:
				t.Errorf("ordinary %d-byte logo refused: %v", len(c.svg), err)
			default:
				if b := img.Bounds(); b.Dx() != svgRasterPx {
					t.Errorf("raster %dx%d, want %d on the long side", b.Dx(), b.Dy(), svgRasterPx)
				}
				if m := Analyze(img); m.Coverage <= 0 {
					t.Errorf("ordinary logo measured as empty: %+v", m)
				}
				t.Logf("ordinary logo measured in %v", elapsed)
			}
		})
	}
}
