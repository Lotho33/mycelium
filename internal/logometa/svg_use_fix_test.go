package logometa

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// oksvg expands <use href="#id"> by calling the drawing function of the def
// again, with no depth or expansion limit: a def that refers back to itself
// (directly or through others) recurses until the stack overflows. A stack
// overflow is a runtime.throw, not a panic: core.Guard in worker() cannot
// catch it and the whole server dies. A DAG of defs that each use the previous
// ones twice expands exponentially instead.
//
// The hostile documents are decoded in a subprocess: the fatal error they used
// to cause would take this test binary down with them.
const recursiveUseSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
	`<defs><g id="a"><use href="#a"/></g></defs><use href="#a"/></svg>`

const mutualUseSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
	`<defs><g id="a"><use href="#b"/></g><g id="b"><use href="#a"/></g></defs><use href="#a"/></svg>`

// nestedUseSVG is acyclic but expands 2^n nodes.
func nestedUseSVG(levels int) string {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><defs>`)
	b.WriteString(`<g id="u0"><rect width="1" height="1" fill="#000"/></g>`)
	for i := 1; i <= levels; i++ {
		fmt.Fprintf(&b, `<g id="u%d"><use href="#u%d"/><use href="#u%d"/></g>`, i, i-1, i-1)
	}
	b.WriteString(`</defs><use href="#u16"/></svg>`)
	return b.String()
}

func TestFixSVGUseRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		svg  string
	}{
		{"self-reference", recursiveUseSVG},
		{"mutual-reference", mutualUseSVG},
		{"exponential-expansion", nestedUseSVG(16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFixSVGUseHelperProcess$")
			cmd.Env = append(os.Environ(), "MYCELIUM_FIX_SVG="+tc.svg)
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

// A logo that reuses a def a bounded number of times is still measured.
func TestFixSVGUseStillMeasured(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("decode() panic: %v", r)
		}
	}()
	img, err := decode([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 50">` +
		`<defs><g id="sq"><rect width="10" height="10" fill="#000"/></g></defs>` +
		`<use href="#sq"/><use href="#sq" x="20"/><use href="#missing"/></svg>`))
	if err != nil {
		t.Fatalf("svg with <use> refused: %v", err)
	}
	if b := img.Bounds(); b.Dx() != svgRasterPx || b.Dy() != svgRasterPx/2 {
		t.Errorf("raster %dx%d, want %dx%d", b.Dx(), b.Dy(), svgRasterPx, svgRasterPx/2)
	}
}

func TestFixSVGUseHelperProcess(t *testing.T) {
	raw := os.Getenv("MYCELIUM_FIX_SVG")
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
