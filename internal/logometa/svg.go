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
	"golang.org/x/image/math/fixed"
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
	// maxSVGStyleEntries: how many class/property pairs a logo's <style> may
	// declare (see checkSVGStyle).
	maxSVGStyleEntries = 4096
	// maxSVGPathLines: how many line segments a logo's paths may be flattened
	// into while it is drawn (see svgLineScanner). A deliberately dense 12 KB
	// logo (700 quadratic curves and 10 circles) flattens into ~511,000, so the
	// limit sits well above what a logo is made of.
	maxSVGPathLines = 1 << 20
	// maxSVGDrawPixels: how many raster pixels the draw may blend in total
	// (see svgLineScanner.Draw). rasterx blends the whole raster once per filled
	// or stroked shape — ScannerGV.Draw hands the vector rasterizer the bounds
	// of the destination, not the extent of the path — so what a document costs
	// is its number of shapes times the area of the raster, and no check here
	// sees that number: a megabyte of simple rects is under maxSVGBytes, far
	// under maxSVGSide, has no <use> or <style> to bound and flattens into 4
	// segments each, 11,763 of them costing 12 s of CPU with both workers in
	// the raster and fetchTimeout long spent on the download. Pixels rather
	// than shapes because a shape costs the area of the raster: 1<<26 is 256
	// full 512x512 rasters, ~0.4 s of drawing, against the ~20 shapes a logo
	// denser than a real one is made of.
	maxSVGDrawPixels = 1 << 26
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
	if err := checkSVGStyle(raw); err != nil {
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
	// Not icon.SetTarget: it composes the shift by -min-x/-min-y *after* the
	// scale, which in rasterx' order (a.Mult(b) applies b first) scales the
	// point but not the shift. A logo declared viewBox="100 100 50 50" would be
	// drawn 100 units past the raster instead of at its top-left corner, i.e.
	// off it, and measured as a transparent image. Scale then Translate is the
	// other way round and shifts by -min-x*scale, which is what the viewBox
	// convention asks for.
	icon.Transform = rasterx.Identity.Scale(float64(w)/vw, float64(h)/vh).
		Translate(-icon.ViewBox.X, -icon.ViewBox.Y)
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
	scanner := &svgLineScanner{
		Scanner:   rasterx.NewScannerGV(w, h, img, img.Bounds()),
		limit:     maxSVGPathLines,
		passLimit: maxSVGDrawPixels / (w * h),
	}
	if err := drawBounded(icon, scanner, w, h); err != nil {
		return nil, err
	}
	return img, nil
}

// errSVGPathTooComplex stops a draw whose paths flatten into more segments
// than maxSVGPathLines allows (see svgLineScanner).
var errSVGPathTooComplex = errors.New("svg path too complex")

// errSVGTooManyShapes stops a draw that blends more pixels than
// maxSVGDrawPixels allows (see svgLineScanner.Draw).
var errSVGTooManyShapes = errors.New("svg over too many drawn shapes")

// svgLineScanner counts what rasterx is asked to draw and stops the draw past
// the limit of each of the two things it counts.
//
// rasterx flattens every quadratic and cubic segment into
// 1+(3*devSquared)^(1/4) lines, devSquared measured on the coordinates the
// transforms map into the raster (fill.go:QuadTo/CubeTo, reached through
// oksvg's SvgPath.DrawTransformed). How many segments a document costs is
// therefore the document's own choice and nothing else bounds it: a single
// Q whose control point sits 3.4e7 user units off its chord asks for
// ~100,000 lines, drawn twice (fill and stroke), so the 120 commands of a
// document under 9 KB cost 61 million of them — seconds of CPU, scaling
// linearly with the document. The byte cap does not see it (a few KB is
// enough) and neither does the viewBox cap, and decode() runs outside
// fetchTimeout with workers = 2: a couple of such URLs would keep both
// workers at 100% CPU for as long as the raster takes. Counting on the way
// out is the only bound that holds: the coordinates rasterx flattens are the
// ones the element transforms of the document produce, which are not readable
// from here. A logo drawn at svgRasterPx stays far below the limit, so
// reaching it means a document written to burn CPU rather than to be measured.
// The number of shapes is bounded the same way, on the way out: every fill or
// stroke rasterx reaches is one Scanner.Draw, and each of those blends the
// whole raster (see maxSVGDrawPixels). Counting them is what bounds a document
// made of nothing but simple shapes, whatever the document is: the shapes a
// <use> expands to are counted here too, and so is any other way of asking for
// a shape.
type svgLineScanner struct {
	rasterx.Scanner
	limit     int
	lines     int
	passLimit int
	passes    int
}

func (s *svgLineScanner) Line(b fixed.Point26_6) {
	if s.lines++; s.lines > s.limit {
		panic(errSVGPathTooComplex)
	}
	s.Scanner.Line(b)
}

// Draw stops the draw past passLimit shapes: the rasterizer blends the whole
// raster for each of them, so the count is what bounds the CPU a document can
// spend here, and passLimit is the pixel budget over the area of this raster.
func (s *svgLineScanner) Draw() {
	if s.passes++; s.passes > s.passLimit {
		panic(errSVGTooManyShapes)
	}
	s.Scanner.Draw()
}

// drawBounded runs icon.Draw, turning the stops raised by svgLineScanner into
// an error. Every other panic is passed on: measure() records it as before.
func drawBounded(icon *oksvg.SvgIcon, scanner rasterx.Scanner, w, h int) (err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if e, ok := r.(error); ok && (errors.Is(e, errSVGPathTooComplex) || errors.Is(e, errSVGTooManyShapes)) {
			err = e
			return
		}
		panic(r)
	}()
	icon.Draw(rasterx.NewDasher(w, h, scanner), 1)
	return nil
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
	// with an id, and those elements as children. Inside <defs> the grouping is
	// the flat one oksvg uses, not the XML nesting (see below). Each <use> is
	// kept once, so the graph never grows past the size of the document.
	type node struct {
		uses     []string
		children []int
	}
	nodes := make([]node, 1)
	byID := map[string][]int{}
	var stack []int // the node each open element adds to
	inDefs := false // oksvg stops following the tree inside <defs>
	defNode := -1   // the node the <defs> list being collected is stored under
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
			var id string
			for _, a := range el.Attr {
				switch {
				case a.Name.Local == "id" && a.Value != "":
					id = a.Value
				case isUse && a.Name.Local == "href" && strings.HasPrefix(a.Value, "#"):
					// xlink:href is accepted by oksvg as well (it matches on
					// the local name), and it recurses the same way. Anything
					// but an ID selector is refused there.
					hrefs = append(hrefs, a.Value[1:])
				}
			}
			target := cur
			if inDefs {
				// oksvg does not nest defs: it collects every element into one
				// list and opens a new def at each element carrying an id,
				// storing the list under the id of its *first* element, or
				// under "" when that element has none. A <use> is drawn as
				// part of the def it is listed in, whether it is a child of
				// the element opening it or a sibling written after it.
				switch {
				case id != "":
					target = len(nodes)
					nodes = append(nodes, node{})
					nodes[cur].children = append(nodes[cur].children, target)
					byID[id] = append(byID[id], target)
				case defNode < 0:
					target = len(nodes)
					nodes = append(nodes, node{})
					byID[""] = append(byID[""], target)
				default:
					target = defNode
				}
				defNode = target
			} else if id != "" {
				target = len(nodes)
				nodes = append(nodes, node{})
				nodes[cur].children = append(nodes[cur].children, target)
				byID[id] = append(byID[id], target)
			}
			if el.Name.Local == "defs" {
				inDefs = true
			}
			nodes[target].uses = append(nodes[target].uses, hrefs...)
			stack = append(stack, target)
		case xml.EndElement:
			if el.Name.Local == "defs" {
				inDefs = false
				defNode = -1
			}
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

// checkSVGStyle refuses an SVG whose <style> declares too many class/property
// pairs. oksvg parses the text of a <style> element — inside <defs> or anywhere
// else — into a map of class to properties, and gives every class its own map
// holding a copy of every property of the rule that names it (public.go:61,88
// -> utils.go:63-89): the memory grows with classes*properties, the square of
// the size of the document, so 10 KB allocate over 30 MB and a document at
// maxSVGBytes gigabytes. Nothing here is drawn from a logo's sheet beyond a
// handful of colours, so anything past a few thousand pairs is a document
// written to be parsed rather than drawn.
func checkSVGStyle(raw []byte) error {
	var style strings.Builder // the text of the <style> being read
	inStyle := false
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = false
	// As in checkSVGUses: without it a document in another encoding would stop
	// this check early and still be parsed by oksvg.
	dec.CharsetReader = charset.NewReaderLabel
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// Same reasoning as in checkSVGUses: an unreadable document is not
			// a document without a <style> in it.
			return fmt.Errorf("svg unreadable: %w", err)
		}
		switch el := tok.(type) {
		case xml.StartElement:
			if el.Name.Local == "style" {
				inStyle, style = true, strings.Builder{}
			}
		case xml.CharData:
			if inStyle {
				style.Write(el)
			}
		case xml.EndElement:
			if el.Name.Local != "style" || !inStyle {
				continue
			}
			inStyle = false
			if pairs := styleEntries(style.String()); pairs > maxSVGStyleEntries {
				return fmt.Errorf("svg style over %d class/property pairs", maxSVGStyleEntries)
			}
		}
	}
	return nil
}

// styleEntries counts the class/property pairs a <style> declares, one map
// entry each once parsed: the classes and the properties of every rule, read
// the way oksvg reads them (rules end at "}", classes are comma-separated,
// properties are ";"-separated).
func styleEntries(css string) int {
	pairs := 0
	for _, rule := range strings.Split(css, "}") {
		open := strings.Index(rule, "{")
		if open == -1 {
			continue
		}
		classes, props := 0, 0
		for _, class := range strings.Split(rule[:open], ",") {
			if strings.TrimSpace(class) != "" {
				classes++
			}
		}
		for _, prop := range strings.Split(rule[open+1:], ";") {
			if strings.TrimSpace(prop) != "" {
				props++
			}
		}
		pairs += classes * props
	}
	return pairs
}
