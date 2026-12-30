package logometa

import (
	"image"
	"sort"

	xdraw "golang.org/x/image/draw"
)

// Edges describes the outer contour of a logo, by thirds of the image (left,
// middle, right): the visible pixels that touch the transparency around it (not
// the holes inside a letter). It is what has to stand out from the picture
// behind; the statistics of the whole logo (Meta) say nothing about it when the
// two differ, as in a white word with a black outline.
type Edges [3]Edge

// Edge is a stretch of contour. Luminances as in Meta, of its bare part: the
// contour with no outline of its own (see Outline).
type Edge struct {
	Low   float32 `json:"lo,omitempty"`
	Mid   float32 `json:"mi,omitempty"`
	High  float32 `json:"hi,omitempty"`
	Share float32 `json:"sh,omitempty"` // how much of the whole contour is here
	// Outline is the share of this contour with a clearly different colour
	// (contrast >= outlineContrast) just inside it: an outline, or a letter on
	// a plate. The logo reads through that step even where the contour itself
	// melts into the background.
	Outline float32 `json:"ou,omitempty"`
}

const (
	// edgeWidth: the contour is measured on a larger copy than the rest, where
	// a thin outline is still a pixel of its own.
	edgeWidth       = 320
	outlineReach    = 6 // pixels of that copy, about 10 on a 1080p home
	outlineContrast = haloContrast
	outlineMin      = 0.15 // of the pixels in reach
)

// Contrast is the WCAG contrast ratio of two luminances, 1 to 21.
func Contrast(a, b float64) float64 {
	if a < b {
		a, b = b, a
	}
	return (a + 0.05) / (b + 0.05)
}

// analyzeEdges measures img's contour, nil when it has none.
func analyzeEdges(img image.Image) *Edges {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if long := max(w, h); long > edgeWidth {
		w, h = max(1, w*edgeWidth/long), max(1, h*edgeWidth/long)
	}
	s := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.ApproxBiLinear.Scale(s, s.Bounds(), img, b, xdraw.Src, nil)

	n := w * h
	lum := make([]float64, n)
	visible := make([]bool, n)
	for i := range visible {
		if a := s.Pix[i*4+3]; a >= visibleAlpha {
			visible[i] = true
			lum[i] = luminance(unpremul(s.Pix[i*4], a), unpremul(s.Pix[i*4+1], a), unpremul(s.Pix[i*4+2], a))
		}
	}

	// The transparency that can be reached from the image's border.
	outside := make([]bool, n)
	stack := make([]int, 0, 2*(w+h))
	reach := func(i int) {
		if !visible[i] && !outside[i] {
			outside[i] = true
			stack = append(stack, i)
		}
	}
	for x := 0; x < w; x++ {
		reach(x)
		reach((h-1)*w + x)
	}
	for y := 0; y < h; y++ {
		reach(y * w)
		reach(y*w + w - 1)
	}
	near := func(i int, fn func(int)) {
		x, y := i%w, i/w
		if x > 0 {
			fn(i - 1)
		}
		if x < w-1 {
			fn(i + 1)
		}
		if y > 0 {
			fn(i - w)
		}
		if y < h-1 {
			fn(i + w)
		}
	}
	for len(stack) > 0 {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		near(i, reach)
	}

	var contour []int
	for i := range visible {
		if !visible[i] {
			continue
		}
		x, y := i%w, i/w
		// The image's border is transparency too: a logo cropped to its bounds.
		on := x == 0 || y == 0 || x == w-1 || y == h-1
		near(i, func(j int) { on = on || outside[j] })
		if on {
			contour = append(contour, i)
		}
	}
	if len(contour) == 0 {
		return nil
	}

	outlined := func(i int) bool {
		x, y := i%w, i/w
		seen, differ := 0, 0
		for v := max(0, y-outlineReach); v <= min(h-1, y+outlineReach); v++ {
			for u := max(0, x-outlineReach); u <= min(w-1, x+outlineReach); u++ {
				if j := v*w + u; visible[j] {
					seen++
					if Contrast(lum[i], lum[j]) >= outlineContrast {
						differ++
					}
				}
			}
		}
		return float64(differ) >= outlineMin*float64(seen)
	}
	type stretch struct {
		lums     []float64
		outlined int
	}
	var parts [3]stretch
	for _, i := range contour {
		st := &parts[(i%w)*3/w]
		if outlined(i) {
			st.outlined++
		} else {
			st.lums = append(st.lums, lum[i])
		}
	}
	measure := func(st stretch) (e Edge) {
		n, total := len(st.lums), len(st.lums)+st.outlined
		if total == 0 {
			return e
		}
		e.Share = round3(float64(total) / float64(len(contour)))
		e.Outline = round3(float64(st.outlined) / float64(total))
		if n == 0 {
			return e
		}
		sort.Float64s(st.lums)
		pct := func(p float64) float32 { return round3(st.lums[min(n-1, int(p*float64(n)))]) }
		e.Low, e.Mid, e.High = pct(0.10), pct(0.50), pct(0.90)
		return e
	}
	out := &Edges{}
	for i := range parts {
		out[i] = measure(parts[i])
	}
	return out
}
