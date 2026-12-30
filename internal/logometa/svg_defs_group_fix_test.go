package logometa

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// oksvg does not walk the XML tree inside <defs>: readStartElement collects
// every element into one list and opens a new def at each element carrying an
// id, storing the whole list under the id of its *first* element, or under ""
// when that element has none. A <use> written as a sibling of the element
// opening the def is therefore drawn as part of that def, while a check that
// follows the XML nesting files it under the document and sees no cycle.
// useF runs the def again for every <use> it lists, so a def that reaches
// itself through a sibling recurses until the stack overflows — a
// runtime.throw that no recover or core.Guard can catch. Without a cycle the
// same grouping expands exponentially, past maxSVGUseExpansions.
const defsSiblingCycleSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
	`<defs><rect id="a" width="1" height="1"/><use href="#a"/></defs><use href="#a"/></svg>`

const defsEmptyIDCycleSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
	`<defs><use href="#"/></defs><use href="#"/></svg>`

// defsSiblingDAG is acyclic, but every def lists two uses of the previous one
// and expands to 2^levels paths.
func defsSiblingDAG(levels int) string {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><defs>`)
	b.WriteString(`<g id="u0"><rect width="1" height="1" fill="#000"/></g>`)
	for i := 1; i <= levels; i++ {
		fmt.Fprintf(&b, `<g id="u%d"/><use href="#u%d"/><use href="#u%d"/>`, i, i-1, i-1)
	}
	fmt.Fprintf(&b, `</defs><use href="#u%d"/></svg>`, levels)
	return b.String()
}

// The two cyclic documents are decoded in a subprocess: the fatal error they
// used to cause would take this test binary down with them.
func TestFixSVGDefsGroupCycleRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		svg  string
	}{
		{"use sibling of the def", defsSiblingCycleSVG},
		{"use with an empty id in defs", defsEmptyIDCycleSVG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFixSVGDefsHelperProcess$")
			cmd.Env = append(os.Environ(), "MYCELIUM_FIX_SVG_DEFS="+tc.svg)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("decode of %s SVG ended the process (%v), want a refused logo:\n%s",
					tc.name, err, out)
			}
			if !strings.Contains(string(out), "refused") {
				t.Fatalf("decode of %s SVG not refused:\n%s", tc.name, out)
			}
			t.Logf("%s: %s", tc.name, strings.TrimSpace(string(out)))
		})
	}
}

func TestFixSVGDefsSiblingDAGRefused(t *testing.T) {
	svg := defsSiblingDAG(14)
	err := checkSVGUses([]byte(svg))
	if err == nil {
		t.Fatalf("%d-byte sibling def DAG passed the use check, want it refused", len(svg))
	}
	t.Logf("refused: %v", err)
}

// Defs grouped the way oksvg groups them but reused a bounded number of times
// are still measured.
func TestFixSVGDefsGroupStillMeasured(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("decode() panic: %v", r)
		}
	}()
	img, err := decode([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 50">` +
		`<defs><g id="sq"><rect width="10" height="10" fill="#000"/></g>` +
		`<g id="two"><use href="#sq"/><use href="#sq" x="20"/></g></defs>` +
		`<use href="#two"/></svg>`))
	if err != nil {
		t.Fatalf("svg with grouped defs refused: %v", err)
	}
	if b := img.Bounds(); b.Dx() != svgRasterPx || b.Dy() != svgRasterPx/2 {
		t.Errorf("raster %dx%d, want %dx%d", b.Dx(), b.Dy(), svgRasterPx, svgRasterPx/2)
	}
}

func TestFixSVGDefsHelperProcess(t *testing.T) {
	raw := os.Getenv("MYCELIUM_FIX_SVG_DEFS")
	if raw == "" {
		return // not the subprocess
	}
	img, err := decode([]byte(raw))
	if err != nil {
		fmt.Printf("refused: %v\n", err)
		return
	}
	fmt.Printf("measured %dx%d\n", img.Bounds().Dx(), img.Bounds().Dy())
}
