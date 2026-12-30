package logometa

import "math"

// The rule clients follow to decide a logo's halo, written here as the
// reference: docs/pileus-contract.md ("Logo readability") describes it and
// testdata/halo_cases.json holds the cases a port has to reproduce.

// Behind is what a third of the logo is drawn over: the luminance of the
// picture there, once the client's gradient is on it.
type Behind struct{ Mean, High float64 }

const (
	// haloContrast: a contour with this contrast needs no help, one with
	// haloLost has none left. A red (0.12) has 3.4 on black and 2.9 on
	// #181528, and reads; WCAG's 3 for large text would already dim it.
	haloContrast = 2.5
	haloLost     = 1.5
	// haloMin: below it the halo would not be noticed.
	haloMin = 0.20
	// haloDarkLum: from this luminance a contour stands out from black
	// (contrast 2.5), so a dark halo is enough; under it only a light one is.
	haloDarkLum = 0.075
	// haloLightShare: when at least this much of what is missing is below
	// haloDarkLum the halo is light.
	haloLightShare = 0.6
	// haloColorful / haloColorMax: around a coloured logo a bright rim is what
	// the eye sees first, so its light halo stays as faint as it was before this
	// rule. Coloured = the channels of the dominant colour (Meta.Color) are at
	// least this far apart.
	haloColorful = 64
	haloColorMax = 0.25
	// haloPartMin: a third holding less of the contour than this is padding or
	// the tail of a letter.
	haloPartMin = 0.08
)

// Halo returns the halo a logo needs: kind "" (none), "light" or "dark", and
// its strength from haloMin to 1.
func Halo(m Meta, behind [3]Behind) (kind string, strength float64) {
	if m.Edges == nil || m.Coverage >= opaqueCoverage {
		return "", 0
	}
	lost := func(lum float32, b float64) float64 {
		c := Contrast(float64(lum), b)
		return min(1, max(0, (haloContrast-c)/(haloContrast-haloLost)))
	}
	var missing, dark float64 // over the whole contour
	for i, e := range m.Edges {
		if e.Share < haloPartMin {
			continue
		}
		var part float64
		for _, p := range [3]struct {
			lum    float32
			weight float64
		}{{e.Low, 0.25}, {e.Mid, 0.5}, {e.High, 0.25}} {
			// Half the third against its average, half against its bright spots.
			l := (lost(p.lum, behind[i].Mean) + lost(p.lum, behind[i].High)) / 2
			l *= p.weight * float64(1-e.Outline)
			part += l
			if float64(p.lum) < haloDarkLum {
				dark += l * float64(e.Share)
			}
			missing += l * float64(e.Share)
		}
		// The worst third decides: a word that vanishes at its end is not read.
		strength = max(strength, part)
	}
	if strength < haloMin {
		return "", 0
	}
	strength = math.Round(strength*100) / 100
	if dark >= haloLightShare*missing {
		r, g, b := m.Color>>16&0xff, m.Color>>8&0xff, m.Color&0xff
		if max(r, g, b)-min(r, g, b) >= haloColorful {
			strength = min(strength, haloColorMax)
		}
		return "light", strength
	}
	return "dark", strength
}

// NeedsBackdrop reports whether m's halo depends on the picture behind. Most
// logos get the same answer on black as on white under the thinnest gradient a
// TV home has there (0.66 black, luminance 0.095): their background is never
// downloaded.
func NeedsBackdrop(m Meta) bool {
	const brightest = 0.095
	on := func(b float64) (string, float64) {
		x := Behind{b, b}
		return Halo(m, [3]Behind{x, x, x})
	}
	kind, least := on(0)
	most := least
	for b := brightest / 8; b <= brightest; b += brightest / 8 {
		k, s := on(b)
		if k != kind {
			return true
		}
		least, most = min(least, s), max(most, s)
	}
	return most-least > 0.1
}

// BehindLogo returns what each third of a logo is drawn over. width is the drawn
// logo's, as a share of the screen; opacity is the client's black gradient at a
// horizontal position (0 = left edge of the screen, 1 = right). With no
// measurement (b nil) nothing is known but the gradient: half of it black, half
// white.
func BehindLogo(b *Backdrop, width float64, opacity func(x float64) float64) (out [3]Behind) {
	for i := range out {
		x := LogoLeft + width*(float64(i)+0.5)/3
		mean, high := 0.0, 1.0
		if b != nil {
			c := min(BackdropCols-1, int((x-LogoLeft)/LogoWidth*BackdropCols))
			mean = float64(b.Mean[c]+b.Mean[c+BackdropCols]) / 2
			high = float64(max(b.High[c], b.High[c+BackdropCols]))
		}
		out[i] = Behind{Under(mean, opacity(x)), Under(high, opacity(x))}
	}
	return out
}

// Under returns the luminance of a picture of luminance lum under a black
// gradient of the given opacity. Opacities mix sRGB values, not light.
func Under(lum, opacity float64) float64 {
	v := lum * 12.92
	if lum > 0.0031308 {
		v = 1.055*math.Pow(lum, 1/2.4) - 0.055
	}
	v *= 1 - opacity
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}
