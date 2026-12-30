package logometa

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// hostileBezierSVG: quadratic segments whose control point sits 3.4e7 user
// units away from the chord they bend. rasterx flattens each of them into
// 1+(3*devSquared)^(1/4) lines, and devSquared is measured on the coordinates
// the transform maps into the raster: ~100,000 lines per command here, drawn
// twice (fill and stroke). The 120 commands of a document under 9 KB ask for
// 61 million segments, which took 3.7 s to rasterize on this machine and scale
// linearly with the document, up to maxSVGBytes. Neither the byte cap nor the
// viewBox cap bounds that, and decode() runs outside fetchTimeout with
// workers = 2: a couple of such URLs would sit both workers at 100% CPU for
// minutes, stalling every logo of the server.
func hostileBezierSVG(commands int) []byte {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">`)
	for i := 0; i < commands; i++ {
		fmt.Fprintf(&b, `<path d="M 10 10 Q 33554431 33554431 0 0" fill="#123" stroke="#000" stroke-width="1"/>`)
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

// denseButNormalLogo: a logo far denser than a real one — 10 paths carrying
// 70 quadratic curves each plus 10 circles, 12.6 KB. Rasterx flattens it into
// 511,122 segments, about half of maxSVGPathLines: the bound is calibrated
// well above what a logo is made of, and the document above asks for 120x
// this one. Its curves stay inside the viewBox and bend by a fraction of it,
// which is what keeps the segment count bounded where theirs does not.
func denseButNormalLogo() []byte {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 200">`)
	for e := 0; e < 10; e++ {
		b.WriteString(`<path d="M 10 10`)
		for i := 0; i < 70; i++ {
			fmt.Fprintf(&b, ` Q %d %d 190 %d`, 20+(i*37+e*13)%160, 20+(i*53+e*29)%160, 10+(i*71+e*17)%180)
		}
		b.WriteString(`" fill="#123" stroke="#000" stroke-width="2"/>`)
	}
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&b, `<circle cx="%d" cy="%d" r="5" fill="#abc"/>`, i%200, (i*7)%200)
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

// A logo whose paths flatten into more segments than the raster can afford is
// refused instead of rasterized, and a normal one is still measured.
func TestFixSVGBezierComplexityCannotStallWorkers(t *testing.T) {
	const bound = 5 * time.Second // a plain 512px raster costs ~5 ms, room for a busy machine
	for _, c := range []struct {
		name    string
		svg     []byte
		wantErr bool
		bound   time.Duration
	}{
		// A refused document stops at maxSVGPathLines segments: the 120
		// commands of the reported case ask for 61 million of them, so this is
		// the whole cost the bound allows, and it is what a worker may spend.
		{"reported-120-Q", hostileBezierSVG(120), true, bound},
		{"scaled-up-to-the-byte-cap", hostileBezierSVG(1000), true, bound},
		// The limit must not reach the curves a real wordmark is made of. This
		// one is deliberately dense (it flattens into ~511,000 segments, half
		// the limit), so it must still be measured.
		{"dense-normal-logo", denseButNormalLogo(), false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			start := time.Now()
			img, err := decode(c.svg)
			elapsed := time.Since(start)
			if c.bound > 0 && elapsed > c.bound {
				t.Fatalf("%d-byte svg took %v, want under %v", len(c.svg), elapsed, c.bound)
			}
			switch {
			case c.wantErr && err == nil:
				t.Errorf("%d-byte svg rasterized in %v, want it refused", len(c.svg), elapsed)
			case c.wantErr && errors.Is(err, errUnsupported):
				t.Errorf("refused as %v, want a complexity error", err)
			case c.wantErr:
				t.Logf("refused in %v: %v", elapsed, err)
			case err != nil:
				t.Errorf("ordinary %d-byte logo refused: %v", len(c.svg), err)
			default:
				if b := img.Bounds(); b.Dx() != svgRasterPx {
					t.Errorf("raster %dx%d, want %dx%d", b.Dx(), b.Dy(), svgRasterPx, svgRasterPx)
				}
				if m := Analyze(img); m.Coverage <= 0 {
					t.Errorf("ordinary logo measured as empty: %+v", m)
				}
				t.Logf("ordinary logo measured in %v", elapsed)
			}
		})
	}
}
