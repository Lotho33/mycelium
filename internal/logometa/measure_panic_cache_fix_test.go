package logometa

import (
	"context"
	"image"
	"sync/atomic"
	"testing"
	"time"
)

// malformedHSLSVG makes oksvg panic while it parses the colour: an HSL with
// empty components reaches ParseSVGColor with a negative slice index
// ("slice bounds out of range [:-1]").
const malformedHSLSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">` +
	`<rect width="100" height="100" fill="hsl(0,,)"/></svg>`

// zeroFrameAnimatedWebP is a 30-byte RIFF/WEBP whose VP8X declares an
// animation (flag 0x02) with no ANMF chunk at all. webp.DecodeConfig accepts
// it, then webp.Decode returns an empty frame list and indexes Image[0]:
// "index out of range [0] with length 0".
func zeroFrameAnimatedWebP() []byte {
	out := []byte("RIFF")
	out = append(out, 22, 0, 0, 0) // RIFF size: WEBP + the VP8X chunk
	out = append(out, "WEBPVP8X"...)
	out = append(out, 10, 0, 0, 0) // VP8X payload is 10 bytes
	// flags, reserved, canvas w-1, canvas h-1: a 2×2 animated canvas, 0 frames
	out = append(out, 0x02, 0, 0, 0, 1, 0, 0, 1, 0, 0)
	return out
}

// A decoder that panics on malformed input must leave a negative entry behind:
// without one every response that carries the logo queues the URL again,
// downloads it again and panics again, for as long as the plugin serves it.
func TestFixPanicInMeasureIsRemembered(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"malformed_hsl_svg", []byte(malformedHSLSVG)},
		{"zero_frame_animated_webp", zeroFrameAnimatedWebP()},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			start()
			mu.Lock()
			entries = map[string]*entry{}
			pending = map[string]bool{}
			mu.Unlock()

			u := "https://example.com/" + c.name
			var downloads atomic.Int32
			origFetch := fetch
			// fetchImage hands the body to decode(): the panic is the one a
			// hostile plugin logo raises on the measuring path.
			fetch = func(_ context.Context, _ string) (image.Image, error) {
				downloads.Add(1)
				return decode(c.raw)
			}
			t.Cleanup(func() { fetch = origFetch })

			// The measurement has settled once the URL left the queue: pending
			// is cleared by measure() itself, panic or not.
			settled := func() bool {
				mu.RLock()
				p := pending[u]
				mu.RUnlock()
				return downloads.Load() > 0 && !p
			}

			if _, ok := Lookup(u); ok {
				t.Fatal("first lookup should miss")
			}
			waitFor(t, settled)

			// Two more responses carrying the same logo.
			for i := 0; i < 2; i++ {
				if _, ok := Lookup(u); ok {
					t.Fatal("a logo that panicked reported as measured")
				}
				time.Sleep(20 * time.Millisecond) // room for a re-queued download
			}

			mu.RLock()
			e := entries[u]
			mu.RUnlock()
			if e == nil {
				t.Fatalf("panic not remembered: %d downloads, entries[%q] = nil", downloads.Load(), u)
			}
			if e.Fail != "panic" {
				t.Errorf("Fail = %q, want \"panic\"", e.Fail)
			}
			if n := downloads.Load(); n != 1 {
				t.Errorf("downloaded %d times, want 1", n)
			}
			// The negative entry is remembered for failTTL, like any decode
			// failure, and no longer.
			if e.expired(now().Add(-time.Second)) {
				t.Error("negative entry expired immediately")
			}
			if !e.expired(now().Add(failTTL + time.Second)) {
				t.Errorf("negative entry outlives failTTL (%v)", failTTL)
			}
		})
	}
}
