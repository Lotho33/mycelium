package engine

import (
	"strconv"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// A scraping plugin extracts a page's fields with several mycelium.dom.*
// calls on the same html string. Re-parsing the whole HTML5 document for
// every call costs an order of magnitude more than the queries themselves,
// so the SDK must parse once per distinct html string.
const domQueryScript = `
local html = DOMHTML
mycelium.dom.query(html, "#main .title")
mycelium.dom.attr(html, ".card[data-id='3']", "href")
mycelium.dom.query_all(html, ".card .year")
mycelium.dom.select(html, ".card img")
mycelium.dom.query(html, ".card[data-id='7'] .title")
mycelium.dom.attr(html, "#meta", "data-year")
mycelium.dom.query_all(html, ".card[data-id='1'] .title")
mycelium.dom.select(html, ".card .year")
mycelium.dom.query(html, ".card[data-id='9'] .title")
mycelium.dom.attr(html, ".card[data-id='11']", "href")
return true
`

// domFixHTML is a ~150KB catalogue page, the kind a plugin downloads and then
// queries field by field.
func domFixHTML() string {
	var b strings.Builder
	b.WriteString("<!DOCTYPE html><html><head><title>Catalogo di prova</title>" +
		"<meta id=\"meta\" data-year=\"2024\"></head><body><div id=\"main\">")
	b.WriteString("<h1 class=\"title\">Titolo principale della serie</h1>")
	b.WriteString("<p class=\"synopsis\">" + strings.Repeat("Una sinossi molto lunga. ", 200) + "</p>")
	for i := 0; i < 700; i++ {
		b.WriteString("<div class=\"card\" data-id=\"" + strconv.Itoa(i) + "\">" +
			"<a href=\"/item/" + strconv.Itoa(i) + "/scheda\" class=\"link\">" +
			"<img src=\"https://example.com/poster/" + strconv.Itoa(i) + ".jpg\" alt=\"Poster " + strconv.Itoa(i) + "\">" +
			"</a>" +
			"<span class=\"title\">Episodio " + strconv.Itoa(i) + " &mdash; il titolo dell'episodio</span>" +
			"<span class=\"year\">20" + strconv.Itoa(i%10+14) + "</span>" +
			"<span class=\"genres\">" + strings.Repeat("genere, ", 12) + "</span>" +
			"</div>")
	}
	b.WriteString("</div></body></html>")
	return b.String()
}

func domFixState(t *testing.T) *lua.LState {
	t.Helper()
	L := lua.NewState()
	t.Cleanup(L.Close)
	attachScope(L, &callScope{})
	RegisterSDK(L, SDKOpts{PluginID: "dom-fix"}, scopeOf(L))
	L.SetGlobal("DOMHTML", lua.LString(domFixHTML()))
	return L
}

func TestDOMQueriesSameHTMLParseOnce(t *testing.T) {
	L := domFixState(t)
	html := domFixHTML()
	if len(html) < 100000 {
		t.Fatalf("test page too small: %d bytes", len(html))
	}
	script := strings.Replace(domQueryScript, "DOMHTML", strconv.Quote(html), 1)

	run := func() {
		if err := L.DoString(script); err != nil {
			t.Fatalf("dom script: %v", err)
		}
	}
	run() // warm up the Lua chunk
	allocs := testing.AllocsPerRun(5, run)
	t.Logf("10 dom queries on a %d byte page: %.0f allocs/op", len(html), allocs)

	// One parse of a page this size allocates in the hundreds of thousands;
	// reusing its document leaves the queries alone. The threshold sits well
	// between the two.
	if allocs > 60000 {
		t.Errorf("10 mycelium.dom.* calls on the same html re-parse the document: %.0f allocs/op, want <= 60000", allocs)
	}
}

// The cached document must belong to the html it was parsed from: a second
// string must not be answered with the first one's nodes.
func TestDOMCacheIsKeyedByHTML(t *testing.T) {
	L := domFixState(t)
	pageA := "<html><body><div id=\"main\"><span class=\"title\">A</span></div></body></html>"
	pageB := "<html><body><div id=\"main\"><span class=\"title\">B</span></div></body></html>"

	for i, page := range []string{pageA, pageB, pageA, pageB} {
		L.SetGlobal("HTML", lua.LString(page))
		want := "A"
		if i%2 == 1 {
			want = "B"
		}
		var got string
		if err := L.DoString(`
			GOT = mycelium.dom.query(HTML, "#main .title")
			GOT2 = mycelium.dom.attr(HTML, "#main span", "class")
		`); err != nil {
			t.Fatalf("dom script: %v", err)
		}
		got = L.GetGlobal("GOT").String()
		if got != want {
			t.Errorf("call %d (html=%s): query returned %q, want %q", i, page, got, want)
		}
		if attr := L.GetGlobal("GOT2").String(); attr != "title" {
			t.Errorf("call %d: attr returned %q, want %q", i, attr, "title")
		}
	}
}

// reset() must not leave the parsed document (and the html it came from) on
// the pooled state, and must not break later queries.
func TestDOMCacheClearedByScopeReset(t *testing.T) {
	L := domFixState(t)
	sc := scopeOf(L)
	script := `
	local page = "<html><body><div id=\"main\"><span class=\"title\">uno</span></div></body></html>"
	local a = mycelium.dom.query(page, "#main .title")
	local b = mycelium.dom.query(page, "#main .title")
	if a ~= "uno" or b ~= "uno" then error("bad query: " .. tostring(a) .. "/" .. tostring(b)) end
	return true
	`
	if err := L.DoString(script); err != nil {
		t.Fatalf("dom script: %v", err)
	}
	sc.reset()
	if err := L.DoString(script); err != nil {
		t.Fatalf("dom script after reset: %v", err)
	}
}

func BenchmarkDOMQueriesSameHTML(b *testing.B) {
	L := lua.NewState()
	defer L.Close()
	attachScope(L, &callScope{})
	RegisterSDK(L, SDKOpts{PluginID: "dom-bench"}, scopeOf(L))
	html := domFixHTML()
	script := strings.Replace(domQueryScript, "DOMHTML", strconv.Quote(html), 1)
	b.SetBytes(int64(len(html)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := L.DoString(script); err != nil {
			b.Fatal(err)
		}
	}
}
