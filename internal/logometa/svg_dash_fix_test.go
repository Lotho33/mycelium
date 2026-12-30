package logometa

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// hostileDashSVG: stroke-dasharray="0.02" (one dash of 1/64 user unit) with a
// huge stroke-dashoffset. rasterx.Dasher.Start walks the dash array one entry
// at a time to reach the offset, so the loop runs dashoffset*64 iterations
// (2.1e9 with 3e7 before the fixed.Int26_6 conversion overflows). Nothing in
// decode() bounds it: fetchTimeout (15 s) covers the HTTP request only, and
// with workers = 2 a couple of such URLs occupy the whole logometa queue for
// as long as the raster takes. The measurement only needs luminance/coverage,
// so the dashes are pure cost here.
func hostileDashSVG(lines int, offset string) []byte {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">`)
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, `<line x1="10" y1="%d" x2="90" y2="%d" stroke="#000" stroke-width="4" stroke-dasharray="0.02" stroke-dashoffset="%s"/>`,
			10+5*i, 90-5*i, offset)
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

// A dashed SVG logo is measured in bounded time: the dash pattern must not
// turn the raster into a loop whose length the document controls.
func TestFixSVGDashArrayCannotStallWorkers(t *testing.T) {
	const bound = 3 * time.Second // a plain 512px raster costs ~5 ms, room for a busy machine
	for _, c := range []struct {
		name   string
		svg    []byte
		offset string
	}{
		{"single-line", hostileDashSVG(1, "1e7"), "1e7"},
		{"four-lines", hostileDashSVG(4, "1e7"), "1e7"},
		{"reported-3e7", hostileDashSVG(1, "3e7"), "3e7"},
	} {
		t.Run(c.name, func(t *testing.T) {
			start := time.Now()
			img, err := decode(c.svg)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if b := img.Bounds(); b.Dx() != svgRasterPx || b.Dy() != svgRasterPx {
				t.Errorf("raster %dx%d, want %dx%d", b.Dx(), b.Dy(), svgRasterPx, svgRasterPx)
			}
			// Still measured, not skipped: the strokes are there.
			if m := Analyze(img); m.Coverage <= 0 {
				t.Errorf("dashed logo measured as empty: %+v", m)
			}
			if elapsed > bound {
				t.Errorf("dashed SVG (stroke-dashoffset=%s) took %v, want under %v", c.offset, elapsed, bound)
			} else {
				t.Logf("dashed SVG (stroke-dashoffset=%s) measured in %v", c.offset, elapsed)
			}
		})
	}
}
