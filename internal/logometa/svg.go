package logometa

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"strings"

	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
	"golang.org/x/net/html/charset"
)

// SVG logos are measured on a raster drawn here: clients draw them as
// vectors (sharp at any size), so a plugin hands out the SVG itself rather
// than a bitmap made for the core. Only the measurement needs pixels.
const (
	maxSVGBytes = 1 << 20 // logos are a few KB; parsing is bounded by this
	svgRasterPx = 512     // longer side of the raster measured
	// maxSVGSide: a logo never declares a viewBox this wide. Beyond it the
	// declared size is meaningless and svgRasterPx*vh would overflow float64.
	maxSVGSide = 1e6
	// maxSVGUseExpansions: how many nodes the <use> elements of a logo may
	// expand to while it is drawn (see svgUseExpansions).
	maxSVGUseExpansions = 4096
)

// looksLikeSVG reports whether raw is an SVG document (the start of it:
// an optional XML prolog, comments or a doctype before <svg).
func looksLikeSVG(raw []byte) bool {
	head := raw
	if len(head) > 4096 {
		head = head[:4096]
	}
	return bytes.Contains(bytes.ToLower(head), []byte("<svg"))
}

// rasterizeSVG draws an SVG logo onto a transparent RGBA image whose longer
// side is svgRasterPx, keeping its aspect ratio. Nothing external is loaded
// (no images, fonts or stylesheets referenced by the document).
func rasterizeSVG(raw []byte) (image.Image, error) {
	if len(raw) > maxSVGBytes {
		return nil, fmt.Errorf("svg over %d KB", maxSVGBytes>>10)
	}
	if err := checkSVGUses(raw); err != nil {
		return nil, err
	}
	icon, err := oksvg.ReadIconStream(bytes.NewReader(raw), oksvg.IgnoreErrorMode)
	if err != nil {
		return nil, fmt.Errorf("svg: %w", err)
	}
	vw, vh := icon.ViewBox.W, icon.ViewBox.H
	if !(vw > 0 && vh > 0) || math.IsInf(vw, 0) || math.IsInf(vh, 0) {
		return nil, fmt.Errorf("svg without a usable size")
	}
	if vw > maxSVGSide || vh > maxSVGSide {
		return nil, fmt.Errorf("svg viewBox too large: %gx%g", vw, vh)
	}
	// The scaled side is clamped to [1, svgRasterPx] before the int()
	// conversion: an out-of-range float would become a negative dimension and
	// panic image.NewRGBA.
	w, h := svgRasterPx, svgRasterPx
	if vw >= vh {
		h = int(math.Min(svgRasterPx, math.Max(1, math.Round(svgRasterPx*vh/vw))))
	} else {
		w = int(math.Min(svgRasterPx, math.Max(1, math.Round(svgRasterPx*vw/vh))))
	}
	icon.SetTarget(0, 0, float64(w), float64(h))
	// Drop the stroke dashes: rasterx.Dasher walks the dash array one entry at
	// a time to reach stroke-dashoffset and once per dash along the path, so
	// a document declaring a tiny dasharray with a huge dashoffset would burn
	// dashoffset*64 iterations per path with no timeout around it (decode is
	// outside fetchTimeout, and workers = 2 would all sit in the raster). The
	// measurement only reads luminance and coverage, which a solid stroke gives
	// just as well.
	for i := range icon.SVGPaths {
		icon.SVGPaths[i].Dash = nil
		icon.SVGPaths[i].DashOffset = 0
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	scanner := rasterx.NewScannerGV(w, h, img, img.Bounds())
	icon.Draw(rasterx.NewDasher(w, h, scanner), 1)
	return img, nil
}

// checkSVGUses refuses an SVG whose <use> elements would expand without
// bounds. oksvg draws a <use> by running the drawing function of the def it
// points to again, with no depth limit: a def that reaches itself (directly or
// through other defs) recurses until the stack overflows, which is a
// runtime.throw — no recover or core.Guard can catch it and the whole server
// ends. A DAG of defs each using the previous ones twice has no cycle but
// expands exponentially, so the number of expanded nodes is bounded too.
func checkSVGUses(raw []byte) error {
	// The document as a graph: one node per element with an id (0 is the
	// document itself), holding the <use> of its subtree up to the next element
	// with an id, and those elements as children. Each <use> is kept once, so the
	// graph never grows past the size of the document.
	type node struct {
		uses     []string
		children []int
	}
	nodes := make([]node, 1)
	byID := map[string][]int{}
	var stack []int // the node each open element adds to
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = false
	// As oksvg does: without it a document in another encoding would stop this
	// check at its first line and still be drawn.
	dec.CharsetReader = charset.NewReaderLabel
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// The document cannot be checked, which is not the same as having
			// nothing to bound: oksvg draws each <use> as it parses it, so an
			// error reported here says nothing about the part read before it.
			// Refuse instead of authorising an unbounded expansion.
			return fmt.Errorf("svg unreadable: %w", err)
		}
		switch el := tok.(type) {
		case xml.StartElement:
			cur := 0
			if len(stack) > 0 {
				cur = stack[len(stack)-1]
			}
			isUse := el.Name.Local == "use"
			var hrefs []string
			for _, a := range el.Attr {
				switch {
				case a.Name.Local == "id" && a.Value != "":
					nodes = append(nodes, node{})
					nodes[cur].children = append(nodes[cur].children, len(nodes)-1)
					cur = len(nodes) - 1
					byID[a.Value] = append(byID[a.Value], cur)
				case isUse && a.Name.Local == "href" && strings.HasPrefix(a.Value, "#"):
					// xlink:href is accepted by oksvg as well (it matches on
					// the local name), and it recurses the same way. Anything
					// but an ID selector is refused there.
					hrefs = append(hrefs, a.Value[1:])
				}
			}
			nodes[cur].uses = append(nodes[cur].uses, hrefs...)
			stack = append(stack, cur)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	// expand counts what drawing a node's subtree expands to.
	const (
		visiting = 1
		done     = 2
	)
	state := make([]uint8, len(nodes))
	count := make([]int, len(nodes))
	var expand func(n int) error
	expand = func(n int) error {
		switch state[n] {
		case done:
			return nil
		case visiting:
			return errors.New("svg use cycle")
		}
		state[n] = visiting
		total := 0
		for _, c := range nodes[n].children {
			if err := expand(c); err != nil {
				return err
			}
			total += count[c]
		}
		for _, id := range nodes[n].uses {
			total++ // the def itself
			for _, c := range byID[id] {
				if err := expand(c); err != nil {
					return err
				}
				total += count[c]
			}
			if total > maxSVGUseExpansions {
				break
			}
		}
		if total > maxSVGUseExpansions {
			return fmt.Errorf("svg over %d use expansions", maxSVGUseExpansions)
		}
		state[n], count[n] = done, total
		return nil
	}
	return expand(0)
}
