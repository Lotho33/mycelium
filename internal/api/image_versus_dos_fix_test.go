package api

import (
	"bytes"
	"image"
	"testing"
	"time"

	webp "github.com/gen2brain/webp"
)

// versusBadgeSource is a badge with transparent margins and an opaque crest in
// the middle, the shape /img/versus is given: opaqueBounds has to look at
// every pixel to find the crest, and the crest is then scaled into
// versusBadgeBox.
func versusBadgeSource(t *testing.T, n int) *image.NRGBA {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	for y := n / 4; y < n*3/4; y++ {
		row := img.Pix[img.PixOffset(0, y):]
		for x := n / 4; x < n*3/4; x++ {
			i := 4 * x
			row[i], row[i+1], row[i+2], row[i+3] = 200, 40, 40, 255
		}
	}
	return img
}

func versusCover(t *testing.T, home, away *image.NRGBA) []byte {
	t.Helper()
	out, err := versusEncode(home, away)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("empty cover")
	}
	return out
}

// A source at the cap (4000x4000 = imgMaxSourcePixels, which imgFetchDecode
// lets through: 16_000_000 is not > 16_000_000) must not cost more than a few
// times a cover of ordinary badges: the work has to stop scaling with the
// source size. serveVersus holds an imgConvSem slot for the whole conversion
// and a low-end box has one slot (imgConversions() == 1), so a request whose
// cost grows with the client-chosen source size queues every other image of
// the dashboard behind it — "busy" after imgQueueWait — from an unauthenticated
// request, repeatable up to the rate limit.
//
// The bound is a ratio, not a wall-clock budget: it holds on a laptop, on a TV
// box and under -race (which slows the per-pixel stages of both covers).
func TestVersusEncode_WorkDoesNotScaleWithSourceSize(t *testing.T) {
	normal := versusBadgeSource(t, 400)
	capped := versusBadgeSource(t, 4000)

	start := time.Now()
	versusCover(t, normal, normal)
	plain := time.Since(start)

	start = time.Now()
	versusCover(t, capped, capped)
	big := time.Since(start)

	t.Logf("cover of 400x400 badges: %v; of 4000x4000 badges: %v (%.1fx)", plain, big, float64(big)/float64(plain))
	if f := float64(big) / float64(plain); f > 8 {
		t.Errorf("a max-size source costs %.1fx an ordinary badge, want <= 8x: it holds a conversion slot that long and queues the whole dashboard", f)
	}
}

// Bounding the work must not turn a big source into an error, and the cover
// keeps its size and its two badges: the fix may only make the same card
// cheaper, never different.
func TestVersusEncode_MaxSourceStillComposes(t *testing.T) {
	img, err := webp.Decode(bytes.NewReader(versusCover(t, versusBadgeSource(t, 4000), versusBadgeSource(t, 4000))))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != versusW || b.Dy() != versusH {
		t.Fatalf("size %v, want %dx%d", b, versusW, versusH)
	}
	// Both badges are red: the crest of each half must still reach its centre.
	for _, x := range []int{versusW/4 + 10, 3*versusW/4 - 10} {
		if r, _, _, _ := img.At(x, versusH/2).RGBA(); r>>8 < 150 {
			t.Errorf("badge centre at x=%d: red %d, want a red badge", x, r>>8)
		}
	}
}
