package logometa

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// oksvg turns the content of a <style> element into a map of class to
// properties, one map per class holding a copy of every property (public.go:61,88
// -> utils.go:63-89): the memory grows as classes*properties, the square of the
// size of the document. A 10 KB logo can make it allocate tens of MB, and a
// document at maxSVGBytes gigabytes, in a worker drawing a plugin's logo.
func styleSheetSVG(wrapper string, classes, props int) string {
	var sel, attr strings.Builder
	for i := 0; i < classes; i++ {
		fmt.Fprintf(&sel, ".c%d,", i)
	}
	for i := 0; i < props; i++ {
		fmt.Fprintf(&attr, "k%d:1;", i)
	}
	return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><` + wrapper + `><style>` +
		strings.TrimSuffix(sel.String(), ",") + "{" + attr.String() + `}</style></` + wrapper + `>` +
		`<rect class="c0" width="10" height="10"/></svg>`
}

func TestFixSVGStyleClassesTimesPropertiesRefused(t *testing.T) {
	const classes, props = 800, 800
	for _, wrapper := range []string{"defs", "g"} {
		svg := styleSheetSVG(wrapper, classes, props)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := rasterizeSVG([]byte(svg))
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("%s: %d KB of svg with %d class/property pairs accepted", wrapper, len(svg)>>10, classes*props)
		}
		if mb := (after.TotalAlloc - before.TotalAlloc) >> 20; mb > 8 {
			t.Errorf("%s: %d KB of svg allocating %d MB", wrapper, len(svg)>>10, mb)
		}
	}
}

// One pair past the bound is refused too: the amplification is quadratic, so
// there is no size at which a document is "close enough" to a logo's sheet.
func TestFixSVGStyleJustOverTheBoundRefused(t *testing.T) {
	svg := styleSheetSVG("defs", maxSVGStyleEntries/64+1, 64)
	if _, err := rasterizeSVG([]byte(svg)); err == nil {
		t.Errorf("%d class/property pairs accepted", (maxSVGStyleEntries/64+1)*64)
	}
}

// What must keep working: a logo whose <style> names a handful of classes, up
// to the bound.
func TestFixSVGStylePlainStillAccepted(t *testing.T) {
	for _, tc := range []struct {
		name           string
		classes, props int
	}{
		{"one class", 1, 3},
		{"a sheet of classes", 16, 16},
		{"at the bound", maxSVGStyleEntries / 64, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rasterizeSVG([]byte(styleSheetSVG("defs", tc.classes, tc.props))); err != nil {
				t.Fatal(err)
			}
		})
	}
}
