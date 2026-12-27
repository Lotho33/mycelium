package logometa

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// oksvg draws a <use> while it parses (public.go:57 -> icon_cursor.go:353 ->
// draw.go:368), so a document whose XML stops being readable *after* the
// recursive part is already drawn by the time the parse error is reported.
// checkSVGUses must not read "I cannot parse this" as "nothing to bound":
// the recursion would overflow the stack of the whole server.
const guardBypassSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
	`<defs><g id="a"><use href="#a"/></g></defs><use href="#a"/>`

func TestFixSVGUseUnreadableTailRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		svg  string
	}{
		{"mismatched-end-element", guardBypassSVG + "</nope></svg>"},
		{"unterminated-attribute", guardBypassSVG + `<g title="x></svg>`},
		{"truncated-document", guardBypassSVG + `<g><rect width="1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkSVGUses([]byte(tc.svg)); err == nil {
				t.Error("checkSVGUses accepted a document it cannot parse")
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestFixSVGUseUnreadableTailHelper$")
			cmd.Env = append(os.Environ(), "MYCELIUM_FIX_SVG_TAIL="+tc.svg)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("decode of %s SVG ended the process (%v), want a refused logo:\n%s",
					tc.name, err, strings.ReplaceAll(string(out), "\n", " | "))
			}
			if !strings.Contains(string(out), "refused") {
				t.Fatalf("decode of %s SVG not refused:\n%s", tc.name, out)
			}
			t.Logf("%s: %s", tc.name, strings.TrimSpace(string(out)))
		})
	}
}

func TestFixSVGUseUnreadableTailHelper(t *testing.T) {
	raw := os.Getenv("MYCELIUM_FIX_SVG_TAIL")
	if raw == "" {
		t.Skip("run by TestFixSVGUseUnreadableTailRefused")
	}
	if _, err := rasterizeSVG([]byte(raw)); err == nil {
		t.Fatal("recursive <use> accepted")
	} else {
		fmt.Printf("refused: %v\n", err)
	}
}
