package logometa

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestFixSVGUseCharsetHelper(t *testing.T) {
	svg := os.Getenv("MYCELIUM_FIX_SVG_CHARSET")
	if svg == "" {
		t.Skip("run by TestFixSVGUseRefusedInAnyEncoding")
	}
	if _, err := rasterizeSVG([]byte(svg)); err == nil {
		t.Fatal("recursive <use> accepted")
	}
}

// oksvg reads any declared encoding: the check must too, or the recursion it
// looks for overflows the stack of the whole server.
func TestFixSVGUseRefusedInAnyEncoding(t *testing.T) {
	for _, enc := range []string{"UTF-8", "ISO-8859-1", "windows-1252"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFixSVGUseCharsetHelper$")
		cmd.Env = append(os.Environ(), "MYCELIUM_FIX_SVG_CHARSET="+
			`<?xml version="1.0" encoding="`+enc+`"?><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">`+
			`<defs><g id="a"><use href="#a"/></g></defs><use href="#a"/></svg>`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: overflow=%v: %.200s", enc, strings.Contains(string(out), "stack overflow"), out)
		}
	}
}

// The <use> of deeply nested groups were copied once per level: a logo of 89 KB
// allocated over 1 GB just to be checked.
func TestFixSVGUseCheckIsLinear(t *testing.T) {
	const n = 4000
	for name, open := range map[string]string{"no id": "<g>", "same id": `<g id="g">`} {
		svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` + strings.Repeat(open, n) +
			strings.Repeat(`<use href="#z"/>`, n) + strings.Repeat("</g>", n) + `</svg>`
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_ = checkSVGUses([]byte(svg))
		runtime.ReadMemStats(&after)
		if mb := (after.TotalAlloc - before.TotalAlloc) >> 20; mb > 50 {
			t.Errorf("%s: %d KB of svg allocate %d MB", name, len(svg)>>10, mb)
		}
	}
}

// What must keep working: a def used many times, through another def too.
func TestFixSVGUsePlainStillAccepted(t *testing.T) {
	svg := `<svg xmlns="http://www.w3.org/2000/svg" id="logo" viewBox="0 0 10 10"><defs><g id="p"><rect width="1" height="1"/></g>` +
		`<g id="q"><use href="#p"/><use href="#p"/></g></defs>` + strings.Repeat(`<use href="#q"/>`, 50) + `</svg>`
	if err := checkSVGUses([]byte(svg)); err != nil {
		t.Fatal(err)
	}
}
