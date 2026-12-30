package logometa

import (
	"image"
	"sort"

	xdraw "golang.org/x/image/draw"
)

// Backdrop is the luminance of the part of a title's background picture that
// ends up behind the logo on a TV home, in BackdropCols x BackdropRows cells,
// row by row from the top left. The picture alone: the client adds its own
// gradient.
type Backdrop struct {
	Mean [BackdropCols * BackdropRows]float32 `json:"m"`
	High [BackdropCols * BackdropRows]float32 `json:"h"` // 90th percentile
}

const (
	BackdropCols = 3
	BackdropRows = 2

	// Where the logo goes on a TV home, as shares of the screen: the same box
	// on every client (Android TV's shell.dart, Vega and Samsung's layout.ts).
	LogoLeft   = 56.0 / 1920
	LogoTop    = 0.085
	LogoWidth  = 0.42 * 0.65
	LogoHeight = 0.14

	// screenAspect and coverAlign: the picture covers a 16:9 screen; a taller
	// one loses its bottom first (Alignment(0, -0.25) in HomeHeroBackground).
	screenAspect = 16.0 / 9
	coverAlign   = -0.25

	backdropCell = 16 // side of the sample taken for a cell
)

// AnalyzeBackdrop measures img, nil when it has no pixels there.
func AnalyzeBackdrop(img image.Image) *Backdrop {
	b := img.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	if w < 16 || h < 16 {
		return nil
	}
	// The part of the picture on screen.
	sw, sh := w, w/screenAspect
	if sh > h {
		sw, sh = h*screenAspect, h
	}
	left := (w - sw) / 2
	top := (h - sh) * (1 + coverAlign) / 2
	zone := image.Rect(
		b.Min.X+int(left+sw*LogoLeft), b.Min.Y+int(top+sh*LogoTop),
		b.Min.X+int(left+sw*(LogoLeft+LogoWidth)), b.Min.Y+int(top+sh*(LogoTop+LogoHeight)),
	).Intersect(b)
	if zone.Empty() {
		return nil
	}
	s := image.NewRGBA(image.Rect(0, 0, BackdropCols*backdropCell, BackdropRows*backdropCell))
	xdraw.BiLinear.Scale(s, s.Bounds(), img, zone, xdraw.Src, nil)
	out := &Backdrop{}
	for c := range out.Mean {
		x0, y0 := c%BackdropCols*backdropCell, c/BackdropCols*backdropCell
		lums := make([]float64, 0, backdropCell*backdropCell)
		sum := 0.0
		for y := y0; y < y0+backdropCell; y++ {
			for x := x0; x < x0+backdropCell; x++ {
				i := s.PixOffset(x, y)
				l := luminance(s.Pix[i], s.Pix[i+1], s.Pix[i+2])
				lums = append(lums, l)
				sum += l
			}
		}
		sort.Float64s(lums)
		out.Mean[c] = round3(sum / float64(len(lums)))
		out.High[c] = round3(lums[len(lums)*9/10])
	}
	return out
}
