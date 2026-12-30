package logometa

import (
	"image"
	"image/color"
	"testing"
)

var (
	inkBlack = color.NRGBA{0, 0, 0, 255}
	inkWhite = color.NRGBA{255, 255, 255, 255}
	inkRed   = color.NRGBA{200, 0, 10, 255} // 0.12
	noFill   = color.NRGBA{}
)

func paint(img *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
}

// canvas is a transparent logo image already at the measuring size.
func canvas() *image.NRGBA { return image.NewNRGBA(image.Rect(0, 0, 300, 90)) }

func TestEdgesIgnoreInnerHoles(t *testing.T) {
	img := canvas()
	paint(img, 30, 10, 270, 80, inkWhite)
	paint(img, 120, 35, 180, 55, inkBlack) // around a hole
	paint(img, 125, 40, 175, 50, noFill)
	for i, e := range analyzeEdges(img) {
		if e.Low < 0.99 || e.Outline != 0 {
			t.Errorf("third %d = %+v: the inkBlack ring around the hole is not contour", i, e)
		}
	}
}

func TestEdgesTwoColours(t *testing.T) {
	img := canvas()
	paint(img, 5, 20, 95, 70, inkBlack)
	paint(img, 205, 20, 295, 70, inkWhite)
	e := analyzeEdges(img)
	if e[0].High > 0.01 || e[2].Low < 0.99 || e[1].Share != 0 {
		t.Errorf("edges = %+v", *e)
	}
	if e[0].Share < 0.49 || e[2].Share < 0.49 {
		t.Errorf("shares = %v %v", e[0].Share, e[2].Share)
	}
}

func TestEdgesOutline(t *testing.T) {
	img := canvas()
	paint(img, 10, 10, 290, 80, inkBlack)
	paint(img, 13, 13, 287, 77, inkWhite) // a white word outlined in black
	for i, e := range analyzeEdges(img) {
		if e.Outline < 0.95 {
			t.Errorf("third %d: outline = %v, want almost all of it", i, e.Outline)
		}
	}
}

// A logo cropped to its bounds touches no transparent pixel, yet it has a
// contour; an empty image has none.
func TestEdgesCroppedAndEmpty(t *testing.T) {
	img := canvas()
	paint(img, 0, 0, 300, 90, inkRed)
	if e := analyzeEdges(img); e == nil || e[1].Mid < 0.10 || e[1].Mid > 0.14 {
		t.Errorf("cropped logo: %+v", e)
	}
	if e := analyzeEdges(canvas()); e != nil {
		t.Errorf("empty image: %+v", *e)
	}
}

func TestAnalyzeBackdropCells(t *testing.T) {
	// A white picture with the box behind the logo's left third black.
	img := image.NewNRGBA(image.Rect(0, 0, 1920, 1080))
	paint(img, 0, 0, 1920, 1080, inkWhite)
	paint(img, 0, 0, 56+175, 1080, inkBlack)
	b := AnalyzeBackdrop(img)
	if b.Mean[0] > 0.05 || b.Mean[3] > 0.05 || b.Mean[1] < 0.95 || b.Mean[5] < 0.95 {
		t.Errorf("mean = %v", b.Mean)
	}
	// A small light in the dark: the average hides it, the 90th percentile
	// doesn't.
	paint(img, 0, 0, 1920, 1080, inkBlack)
	paint(img, 56, 92, 56+175, 92+20, inkWhite)
	b = AnalyzeBackdrop(img)
	if b.Mean[0] > 0.35 || b.High[0] < 0.9 {
		t.Errorf("mean %v high %v", b.Mean[0], b.High[0])
	}
}

// A poster used as background covers the screen: only its middle shows.
func TestAnalyzeBackdropCoversTheScreen(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 200, 300)) // 112.5 of 300 rows on screen
	paint(img, 0, 0, 200, 300, inkWhite)
	paint(img, 0, 70, 200, 183, inkBlack) // rows 70.3 to 182.8
	if b := AnalyzeBackdrop(img); b.High[0] > 0.01 || b.High[5] > 0.01 {
		t.Errorf("high = %v, want the rows on screen only", b.High)
	}
	if AnalyzeBackdrop(image.NewNRGBA(image.Rect(0, 0, 1, 1))) != nil {
		t.Error("a 1x1 picture was measured")
	}
}
