package engine

import (
	"bytes"
	"encoding/xml"
	"io"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// xmlCharDataDoc builds the shape a plugin gets from an RSS <description>:
// one text run per inline markup element, all inside a single parent. The Go
// decoder emits one CharData token per run (the child elements split them), so
// the document's structure — which is the attacker's — picks the run count.
func xmlCharDataDoc(runs, chunk int) string {
	var b strings.Builder
	b.WriteString("<doc><description>")
	for i := 0; i < runs; i++ {
		b.WriteString(strings.Repeat("x", chunk))
		b.WriteString("<b></b>")
	}
	b.WriteString("</description></doc>")
	return b.String()
}

// xmlBareDoc is the same document with the text removed: identical node count
// and identical structure, so the difference between the two parses is exactly
// what accumulating the text costs.
func xmlBareDoc(runs int) string {
	var b strings.Builder
	b.WriteString("<doc><description>")
	for i := 0; i < runs; i++ {
		b.WriteString("<b></b>")
	}
	b.WriteString("</description></doc>")
	return b.String()
}

func countCharData(t *testing.T, doc string) int {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(doc))
	n := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return n
		}
		if err != nil {
			t.Fatalf("decoding the probe document: %v", err)
		}
		if _, ok := tok.(xml.CharData); ok {
			n++
		}
	}
}

// parseAllocs returns the bytes xmlToLua allocated for doc, taking the minimum
// over a few runs so a stray allocation elsewhere cannot inflate it. The LState
// is built up front so its own allocations are not counted.
func parseAllocs(t *testing.T, L *lua.LState, doc string) uint64 {
	t.Helper()
	best := uint64(^uint64(0))
	for i := 0; i < 5; i++ {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		if _, err := xmlToLua(L, []byte(doc)); err != nil {
			t.Fatalf("xmlToLua: %v", err)
		}
		runtime.ReadMemStats(&after)
		if d := after.TotalAlloc - before.TotalAlloc; d < best {
			best = d
		}
	}
	return best
}

// An XML document whose text is broken up by inline markup is the normal case,
// not a pathological one: every RSS <description> full of <b>/<i>/<a> looks
// like this. The run count is chosen by the remote document, and re-copying the
// whole accumulated text at every CharData cost O(text length * runs): 20,000
// characters split in 400 runs cost ~2.5 MB more than the same document with no
// text, against ~0.15 MB for 25 runs — 16x the runs bought 16x the memory. The
// accumulation has to be amortised, so its cost tracks the text length and not
// how the document fragments it.
//
// The two documents below differ only in their text (same nodes, same
// structure), so the gap between them is purely the accumulation cost.
func TestXMLToLua_CharDataTextIsNotQuadratic(t *testing.T) {
	const total = 20000
	L := lua.NewState()
	defer L.Close()

	cases := []struct {
		runs  int
		chunk int
	}{
		{25, total / 25},
		{400, total / 400},
	}

	textCost := make([]uint64, len(cases))
	for i, c := range cases {
		doc := xmlCharDataDoc(c.runs, c.chunk)
		if got := countCharData(t, doc); got != c.runs {
			t.Fatalf("probe document has %d CharData tokens, want %d (the run count drives the cost)", got, c.runs)
		}
		withText := parseAllocs(t, L, doc)
		bare := parseAllocs(t, L, xmlBareDoc(c.runs))
		if withText < bare {
			t.Fatalf("the text document allocated less (%d) than the same document without text (%d)", withText, bare)
		}
		textCost[i] = withText - bare
	}

	// Linear in the text: the chunk copies, the builder's growth and the final
	// _text string, a handful of multiples of 20,000 bytes.
	if budget := 8 * total; textCost[1] > uint64(budget) {
		t.Errorf("400 CharData runs of %d chars cost %d bytes to accumulate, budget %d — "+
			"xmlToLua is still re-copying the accumulated text per run", total, textCost[1], budget)
	}
	// And independent of the fragmentation: the same text in 16x more runs may
	// not cost more than a small multiple of the same text in 25 runs.
	if ratio := float64(textCost[1]) / float64(textCost[0]); ratio > 3 {
		t.Errorf("400 runs cost %.1fx the 25-run accumulation (%d vs %d bytes), want a small multiple — "+
			"the cost is quadratic in the run count", ratio, textCost[1], textCost[0])
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The accumulation must not change a single _text byte
// ─────────────────────────────────────────────────────────────────────────────

// legacyXMLToLua is xmlToLua as it was: the per-run string concatenation. It is
// the reference the rewritten accumulation is compared against, so it must not
// be "improved" along with the production code.
func legacyXMLToLua(L *lua.LState, data []byte) (*lua.LTable, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []*lua.LTable
	var root *lua.LTable
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			node := L.NewTable()
			node.RawSetString("_tag", lua.LString(t.Name.Local))
			node.RawSetString("_text", lua.LString(""))
			attrs := L.NewTable()
			for _, a := range t.Attr {
				attrs.RawSetString(a.Name.Local, lua.LString(a.Value))
			}
			node.RawSetString("_attrs", attrs)
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Append(node)
			}
			stack = append(stack, node)
			if root == nil {
				root = node
			}
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				text := strings.TrimSpace(string(t))
				if text != "" {
					cur := stack[len(stack)-1]
					existing := string(cur.RawGetString("_text").(lua.LString))
					if existing == "" {
						cur.RawSetString("_text", lua.LString(text))
					} else {
						cur.RawSetString("_text", lua.LString(existing+" "+text))
					}
				}
			}
		}
	}
	if root == nil {
		return L.NewTable(), nil
	}
	return root, nil
}

// dumpXMLNode flattens a parsed node back into a comparable form: tag,
// attributes (sorted, since a Lua table ranges over a Go map) and children in
// document order.
func dumpXMLNode(n *lua.LTable) string {
	var b strings.Builder
	if tag, ok := n.RawGetString("_tag").(lua.LString); ok {
		b.WriteString(string(tag))
	}
	var attrs []string
	if t, ok := n.RawGetString("_attrs").(*lua.LTable); ok {
		t.ForEach(func(k, v lua.LValue) {
			attrs = append(attrs, k.String()+"="+v.String())
		})
	}
	sort.Strings(attrs)
	for _, a := range attrs {
		b.WriteString(" " + a)
	}
	if text, ok := n.RawGetString("_text").(lua.LString); ok {
		b.WriteString(" text=" + strconv.Quote(string(text)))
	}
	for i := 1; ; i++ {
		child, ok := n.RawGetInt(i).(*lua.LTable)
		if !ok {
			break
		}
		b.WriteString("\n  " + dumpXMLNode(child))
	}
	return b.String()
}

func TestXMLToLua_SameAsLegacy(t *testing.T) {
	docs := []string{
		"",
		"<a/>",
		"<a>text</a>",
		"<a>  spaced  </a>",
		"<a>one<b></b>two<i></i>three</a>",
		"<a>one<b>bold</b>two</a>",
		"<doc><description>a<b></b> &amp; b<i></i>c</description></doc>",
		"<a>\n\t<!-- comment -->\nx\n</a>",
		"<a><![CDATA[raw <b> text ]]></a>",
		"<r attr=\"1\" x='2'><c d=\"3\">v</c><e/></r>",
		"<a>  leading   middle   trailing  </a>",
		"<a>&lt;escaped&gt; and more</a>",
		"<a><b><c>deep</c></b>tail</a>",
		"<a>one</a>",
		"<a>1<b></b>2<b></b>3<b></b>4<b></b>5</a>",
		strings.Repeat("<a>", 20) + "leaf" + strings.Repeat("</a>", 20),
		xmlCharDataDoc(30, 40),
	}
	L := lua.NewState()
	defer L.Close()
	for _, doc := range docs {
		want, werr := legacyXMLToLua(L, []byte(doc))
		got, gerr := xmlToLua(L, []byte(doc))
		if (werr == nil) != (gerr == nil) {
			t.Errorf("xmlToLua(%q) error %v, legacy error %v", doc, gerr, werr)
			continue
		}
		if werr != nil {
			continue
		}
		if w, g := dumpXMLNode(want), dumpXMLNode(got); w != g {
			t.Errorf("xmlToLua(%q) differs from the legacy accumulator:\n new  %s\n want %s", doc, g, w)
		}
	}
}
