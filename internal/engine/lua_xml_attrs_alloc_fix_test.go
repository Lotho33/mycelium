package engine

import (
	"bytes"
	"encoding/xml"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// The XML shape a podcast feed has: hundreds of elements that carry no
// attributes at all (guid, title, pubDate, description, itunes:duration); only
// <enclosure> has any. xmlToLua used to build a 32-slot table for every one of
// them, so the remote document's element count decided how much memory a plugin
// burned per call.

// xmlRepeatDoc is n sibling elements of one tag, optionally with attributes,
// and nothing else: identical structure, so the difference between two parses
// is exactly what the per-element tables cost.
func xmlRepeatDoc(tag string, n int, attrs string) string {
	var b strings.Builder
	b.WriteString("<doc>")
	for i := 0; i < n; i++ {
		b.WriteString("<" + tag + attrs + "/>")
	}
	b.WriteString("</doc>")
	return b.String()
}

// xmlAllocBytes returns the bytes fn allocated, minimum over a few runs so a
// stray allocation elsewhere cannot inflate it.
func xmlAllocBytes(fn func()) uint64 {
	best := uint64(^uint64(0))
	for i := 0; i < 5; i++ {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		if d := after.TotalAlloc - before.TotalAlloc; d < best {
			best = d
		}
	}
	return best
}

// legacyXMLParse is xmlToLua as it was: an unconditional L.NewTable() for
// _attrs. It is the reference the fix is measured against, so it must not be
// "improved" along with the production code.
func legacyXMLParse(L *lua.LState, data []byte) (*lua.LTable, error) {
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
				stack[len(stack)-1].Append(node)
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
		}
	}
	if root == nil {
		return L.NewTable(), nil
	}
	return root, nil
}

func xmlParsePerElement(t *testing.T, fn func(*lua.LState, []byte) (*lua.LTable, error), L *lua.LState, doc string, n int) float64 {
	t.Helper()
	total := xmlAllocBytes(func() {
		if _, err := fn(L, []byte(doc)); err != nil {
			t.Fatalf("%v", err)
		}
	})
	base := xmlAllocBytes(func() {
		if _, err := fn(L, []byte(xmlRepeatDoc("e", 0, ""))); err != nil {
			t.Fatalf("%v", err)
		}
	})
	return float64(total-base) / float64(n)
}

// An element with no attributes must not cost a full pre-allocated table: the
// only thing worth more than the array part of that table is not building it at
// all, and here the attributes are simply absent. The saving is measured against
// the price of one empty L.NewTable() in this same process, so the bound tracks
// gopher-lua's table cost instead of a number typed in by hand.
func TestXMLToLuaAttrlessElementsDoNotPayForAnAttrsTable(t *testing.T) {
	L := lua.NewState()
	defer L.Close()

	const n = 500
	doc := xmlRepeatDoc("e", n, "")

	emptyTable := float64(xmlAllocBytes(func() { _ = L.NewTable() }))
	legacy := xmlParsePerElement(t, legacyXMLParse, L, doc, n)
	prod := xmlParsePerElement(t, xmlToLua, L, doc, n)

	t.Logf("attrless element: %.0f B with the legacy parser, %.0f B now (one empty L.NewTable() is %.0f B)", legacy, prod, emptyTable)

	if saving := legacy - prod; saving < emptyTable*0.9 {
		t.Errorf("an attribute-less element saved only %.0f B against the legacy parser (%.0f vs %.0f B), "+
			"want at least the %.0f B of the empty _attrs table it used to allocate — "+
			"xmlToLua still builds a table for every element", saving, prod, legacy, emptyTable*0.9)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// _attrs stays a table: the docs promise { _tag, _text, _attrs, [1..n] }
// ─────────────────────────────────────────────────────────────────────────────

// Skipping the field (or setting nil) would also save the table, but it turns
// node._attrs into nil and every plugin that walks it with pairs() or reads
// node._attrs.name would break on an attribute-less element. The shape has to
// survive; only the size changes.
func TestXMLToLuaAttrsStaysATableForLua(t *testing.T) {
	L := lua.NewState()
	defer L.Close()
	L.SetGlobal("xmlmod", buildXMLModule(L))

	script := `
		local n, err = xmlmod.parse('<r a="1"><b/><c x="2" y="3"/></r>')
		assert(err == nil, tostring(err))
		assert(type(n._attrs) == 'table', '_attrs of the root must be a table')
		assert(n._attrs.a == '1', '_attrs.a')
		local count = 0
		for _, v in pairs(n[1]._attrs) do count = count + 1 end
		assert(count == 0, 'an attribute-less node must have an empty _attrs table, got ' .. count)
		assert(n[1]._attrs.anything == nil, 'a missing attribute must read as nil')
		assert(n[2]._attrs.x == '2' and n[2]._attrs.y == '3', 'nested attributes')
	`
	if err := L.DoString(script); err != nil {
		t.Errorf("mycelium.xml.parse on an attribute-less node: %v", err)
	}
}

func countLuaKeys(tb *lua.LTable) int {
	n := 0
	tb.ForEach(func(k, v lua.LValue) { n++ })
	return n
}

// walkXMLNodes checks the shape every node keeps: _tag, _text, an _attrs table
// holding exactly the element's attributes, and the children in document order.
func walkXMLNodes(t *testing.T, n *lua.LTable, wantTag, wantText string, wantAttrs map[string]string, wantChildren int) {
	t.Helper()
	if got, ok := n.RawGetString("_tag").(lua.LString); !ok || string(got) != wantTag {
		t.Errorf("node %q: _tag = %v", wantTag, n.RawGetString("_tag"))
	}
	if text, ok := n.RawGetString("_text").(lua.LString); !ok || text != lua.LString(wantText) {
		t.Errorf("node %q: _text = %v, want %q", wantTag, n.RawGetString("_text"), wantText)
	}
	attrs, ok := n.RawGetString("_attrs").(*lua.LTable)
	if !ok {
		t.Fatalf("node %q: _attrs is %v (%T), want a table", wantTag, n.RawGetString("_attrs"), n.RawGetString("_attrs"))
	}
	got := map[string]string{}
	attrs.ForEach(func(k, v lua.LValue) {
		got[k.String()] = v.String()
	})
	if len(got) != len(wantAttrs) {
		t.Errorf("node %q: _attrs = %v, want %v", wantTag, got, wantAttrs)
	}
	for k, want := range wantAttrs {
		if got[k] != want {
			t.Errorf("node %q: _attrs[%q] = %q, want %q", wantTag, k, got[k], want)
		}
	}
	// The array part must stay untouched: _attrs holds string keys only, so a
	// plugin's #node._attrs has to read 0 either way.
	if attrs.Len() != 0 {
		t.Errorf("node %q: _attrs has %d array slots, want 0", wantTag, attrs.Len())
	}
	children := 0
	for i := 1; ; i++ {
		if _, ok := n.RawGetInt(i).(*lua.LTable); !ok {
			break
		}
		children++
	}
	if children != wantChildren {
		t.Errorf("node %q: %d children, want %d", wantTag, children, wantChildren)
	}
}

func TestXMLToLuaNodeShapeIsUnchanged(t *testing.T) {
	doc := `<r version="2.0"><item><title>t</title><guid>g</guid>` +
		`<enclosure url="u" length="1" type="audio/mpeg"/></item><empty/></r>`
	L := lua.NewState()
	defer L.Close()

	root, err := xmlToLua(L, []byte(doc))
	if err != nil {
		t.Fatalf("xmlToLua: %v", err)
	}
	walkXMLNodes(t, root, "r", "", map[string]string{"version": "2.0"}, 2)

	item, _ := root.RawGetInt(1).(*lua.LTable)
	if item == nil {
		t.Fatal("the <item> child is missing")
	}
	walkXMLNodes(t, item, "item", "", nil, 3)
	title, _ := item.RawGetInt(1).(*lua.LTable)
	walkXMLNodes(t, title, "title", "t", nil, 0)
	enclosure, _ := item.RawGetInt(3).(*lua.LTable)
	walkXMLNodes(t, enclosure, "enclosure", "", map[string]string{"url": "u", "length": "1", "type": "audio/mpeg"}, 0)

	empty, _ := root.RawGetInt(2).(*lua.LTable)
	walkXMLNodes(t, empty, "empty", "", nil, 0)
}

// A full feed parse, to keep the shape check on the document a plugin actually
// sees rather than on a hand-made one.
func TestXMLToLuaFeedShape(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<rss version="2.0"><channel>`)
	for i := 0; i < 250; i++ {
		b.WriteString("<item><title>t" + strconv.Itoa(i) + "</title><pubDate>d</pubDate>")
		b.WriteString(`<enclosure url="u" length="1" type="audio/mpeg"/></item>`)
	}
	b.WriteString("</channel></rss>")

	L := lua.NewState()
	defer L.Close()
	root, err := xmlToLua(L, []byte(b.String()))
	if err != nil {
		t.Fatalf("xmlToLua: %v", err)
	}
	if root.RawGetString("_tag").(lua.LString) != lua.LString("rss") {
		t.Fatalf("root tag = %v, want rss", root.RawGetString("_tag"))
	}
	attrs := root.RawGetString("_attrs").(*lua.LTable)
	if got := attrs.RawGetString("version").String(); got != "2.0" {
		t.Errorf(`root _attrs.version = %q, want "2.0"`, got)
	}
	channel, _ := root.RawGetInt(1).(*lua.LTable)
	walkXMLNodes(t, channel, "channel", "", nil, 250)
	for i := 1; i <= 250; i++ {
		item, ok := channel.RawGetInt(i).(*lua.LTable)
		if !ok {
			t.Fatalf("item %d is missing", i)
		}
		walkXMLNodes(t, item, "item", "", nil, 3)
		if a, ok := item.RawGetString("_attrs").(*lua.LTable); !ok {
			t.Errorf("item %d: _attrs = %v, want a table", i, item.RawGetString("_attrs"))
		} else if n := countLuaKeys(a); n != 0 {
			t.Errorf("item %d: _attrs holds %d keys, want none", i, n)
		}
	}
}
