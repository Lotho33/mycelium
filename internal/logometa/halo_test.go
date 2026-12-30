package logometa

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

type haloCase struct {
	Name     string        `json:"name"`
	Coverage float32       `json:"coverage"`
	Color    uint32        `json:"color"`  // LogoMeta.color, in decimal
	Edges    [3][5]float32 `json:"edges"`  // lum_low, lum_mid, lum_high, share, outline
	Behind   [3][2]float64 `json:"behind"` // mean, high
	Kind     string        `json:"kind"`
	Strength float64       `json:"strength"`
}

// The cases ports of the rule copy. HALO_CASES=write recomputes the results.
func TestHaloCases(t *testing.T) {
	const path = "testdata/halo_cases.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Halo  []haloCase   `json:"halo"`
		Under [][3]float64 `json:"under"` // luminance, opacity, result
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Halo) == 0 || len(file.Under) == 0 {
		t.Fatal("no cases")
	}
	for i, c := range file.Halo {
		m := Meta{Coverage: c.Coverage, Color: c.Color, Edges: &Edges{}}
		var behind [3]Behind
		for j, e := range c.Edges {
			m.Edges[j] = Edge{Low: e[0], Mid: e[1], High: e[2], Share: e[3], Outline: e[4]}
			behind[j] = Behind{c.Behind[j][0], c.Behind[j][1]}
		}
		kind, strength := Halo(m, behind)
		if os.Getenv("HALO_CASES") == "write" {
			file.Halo[i].Kind, file.Halo[i].Strength = kind, strength
		} else if kind != c.Kind || math.Abs(strength-c.Strength) > 0.011 {
			t.Errorf("%s: %q %.2f, want %q %.2f", c.Name, kind, strength, c.Kind, c.Strength)
		}
	}
	for i, u := range file.Under {
		got := Under(u[0], u[1])
		if os.Getenv("HALO_CASES") == "write" {
			file.Under[i][2] = math.Round(got*10000) / 10000
		} else if math.Abs(got-u[2]) > 0.0002 {
			t.Errorf("Under(%v, %v) = %.4f, want %v", u[0], u[1], got, u[2])
		}
	}
	if os.Getenv("HALO_CASES") == "write" {
		out, _ := json.MarshalIndent(file, "", " ")
		if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A logo NeedsBackdrop skips gets, from a client that does not know the
// picture, the halo it would get knowing it.
func TestNeedsBackdropSkipsOnlyWhereItChangesNothing(t *testing.T) {
	opacity := func(float64) float64 { return 0.667 }
	skipped := 0
	for lum := float32(0); lum <= 1; lum += 0.01 {
		for _, col := range []uint32{0, 0xc1000a} {
			e := Edge{Low: lum, Mid: lum, High: lum, Share: 0.33}
			m := Meta{Coverage: 0.3, Color: col, Edges: &Edges{e, e, e}}
			if NeedsBackdrop(m) {
				continue
			}
			skipped++
			kind, strength := Halo(m, BehindLogo(nil, LogoWidth, opacity))
			for _, bg := range []float32{0, 0.2, 0.5, 1} {
				b := &Backdrop{}
				for i := range b.Mean {
					b.Mean[i], b.High[i] = bg, bg
				}
				if k, s := Halo(m, BehindLogo(b, LogoWidth, opacity)); k != kind || math.Abs(s-strength) > 0.11 {
					t.Errorf("lum %.2f #%06x on %.1f: %q %.2f, unknown picture %q %.2f", lum, col, bg, k, s, kind, strength)
				}
			}
		}
	}
	if skipped < 100 {
		t.Errorf("only %d skipped", skipped)
	}
}

func TestBehindLogoUnknownPicture(t *testing.T) {
	b := BehindLogo(nil, LogoWidth, func(float64) float64 { return 0.5 })
	if b[0].Mean != 0 || math.Abs(b[0].High-Under(1, 0.5)) > 1e-9 {
		t.Errorf("behind = %+v", b)
	}
}
