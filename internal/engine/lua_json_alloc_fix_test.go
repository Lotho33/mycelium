package engine

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// Every plugin RPC result goes through luaValueToJSON, and it serialised each
// string and key with json.Marshal: one encoder, one reflection walk and
// several growing []byte per string. A catalog of 200 items with ~10 string
// fields each (≈63 KB of JSON) cost 14,400 allocations and ~375 KB per call on
// top of the payload itself, all of it GC churn on the request path.
const allocCatalogSrc = `
local function item(i)
	return {
		id = "item_" .. i,
		title = "Some title number " .. i .. " with <html> & quotes\"",
		year = 2000 + i,
		rating = 4.5,
		duration = 3600 + i,
		poster = "https://example.com/p/" .. i .. ".jpg",
		genre = "Action",
		synopsis = "A long synopsis " .. string.rep("x", 60) .. " for item " .. i,
		lang = "en",
		popular = true,
	}
end
local out = {}
for i = 1, 200 do out[i] = item(i) end
return out
`

// allocCatalog returns the 200-item catalog result a get_catalog/search call
// would hand to the serialiser.
func allocCatalog(t *testing.T) *lua.LTable {
	t.Helper()
	L := lua.NewState()
	defer L.Close()
	if err := L.DoString(allocCatalogSrc); err != nil {
		t.Fatal(err)
	}
	tbl, ok := L.Get(-1).(*lua.LTable)
	if !ok {
		t.Fatalf("catalog result is %T, want *lua.LTable", L.Get(-1))
	}
	return tbl
}

// The serialiser must not allocate per string: the result is written with
// direct buffer writes, so what is left is the output buffer's growth, the
// conversion guard and the boxed keys of the top-level array. The json.Marshal
// version measured 14,400 allocs/op for the same table.
func TestLuaValueToJSON_NoAllocPerString(t *testing.T) {
	tbl := allocCatalog(t)

	var out bytes.Buffer
	allocs := testing.AllocsPerRun(30, func() {
		out.Reset()
		luaValueToJSON(&out, tbl)
	})
	if allocs > 1200 {
		t.Errorf("serialising a 200-item catalog cost %.0f allocs/op, budget 1200 — "+
			"luaValueToJSON is still allocating per string/key", allocs)
	}
	if got, want := out.Len(), 62969; got != want {
		t.Errorf("catalog JSON is %d bytes, want %d", got, want)
	}
}

func BenchmarkLuaValueToJSON(b *testing.B) {
	L := lua.NewState()
	defer L.Close()
	if err := L.DoString(allocCatalogSrc); err != nil {
		b.Fatal(err)
	}
	tbl := L.Get(-1).(*lua.LTable)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var buf bytes.Buffer
		luaValueToJSON(&buf, tbl)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The direct writer must not change a single output byte
// ─────────────────────────────────────────────────────────────────────────────

// legacyLuaValueToJSON is the serialiser as it was: json.Marshal per string and
// key, ForEach for both passes. It is the reference the new code is compared
// against, so it must not be "improved" along with the production code.
func legacyLuaValueToJSON(w *bytes.Buffer, v lua.LValue, g *luaConvGuard) {
	switch val := v.(type) {
	case *lua.LNilType:
		w.WriteString("null")
	case lua.LBool:
		if bool(val) {
			w.WriteString("true")
		} else {
			w.WriteString("false")
		}
	case lua.LNumber:
		f := float64(val)
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0):
			w.WriteString("null")
		case float64(int64(f)) == f:
			w.WriteString(strconv.FormatInt(int64(f), 10))
		default:
			w.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
		}
	case lua.LString:
		b, _ := json.Marshal(string(val))
		w.Write(b)
	case *lua.LTable:
		if !g.enter(val) {
			w.WriteString("null")
			return
		}
		legacyLuaTableToJSON(w, val, g)
		g.leave(val)
	default:
		b, _ := json.Marshal(v.String())
		w.Write(b)
	}
}

func legacyLuaTableToJSON(w *bytes.Buffer, t *lua.LTable, g *luaConvGuard) {
	isArray := true
	maxIdx := 0
	t.ForEach(func(k, _ lua.LValue) {
		if n, ok := k.(lua.LNumber); ok {
			idx := int(n)
			if float64(idx) == float64(n) && idx >= 1 {
				if idx > maxIdx {
					maxIdx = idx
				}
				return
			}
		}
		isArray = false
	})
	if isArray && maxIdx == t.Len() {
		w.WriteByte('[')
		for i := 1; i <= maxIdx; i++ {
			if i > 1 {
				w.WriteByte(',')
			}
			legacyLuaValueToJSON(w, t.RawGetInt(i), g)
		}
		w.WriteByte(']')
		return
	}
	w.WriteByte('{')
	first := true
	t.ForEach(func(k, v lua.LValue) {
		if !first {
			w.WriteByte(',')
		}
		first = false
		kb, _ := json.Marshal(k.String())
		w.Write(kb)
		w.WriteByte(':')
		legacyLuaValueToJSON(w, v, g)
	})
	w.WriteByte('}')
}

// TestWriteJSONString_MatchesEncodingJSON pins the escaping: plugin output is
// the payload clients parse, so the direct writer has to produce exactly what
// encoding/json produces by default (its escapeHTML is on).
func TestWriteJSONString_MatchesEncodingJSON(t *testing.T) {
	cases := []string{
		"", "plain", `quote" and backslash\`, "tab\there\nnewline\rcarriage",
		"bell\bform\f", "\x00\x01\x1f\x7f", "<html> & \"attr\"", "a<b>c>d&e",
		"ü中文🎬", "\u2028\u2029", "invalid: \xff\xfe byte", "mixed \xc3\xa9 and \xc3",
		"\xed\xa0\x80", string([]byte{0xf0, 0x9f, 0x8e}), "trailing \xe2\x80",
		strings.Repeat("x", 64), "emoji 🎬 <b>&</b> \"q\"",
	}
	for _, s := range cases {
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		var got bytes.Buffer
		writeJSONString(&got, s)
		if got.String() != string(want) {
			t.Errorf("writeJSONString(%q) = %s, want %s", s, got.String(), want)
		}
		if !json.Valid(got.Bytes()) {
			t.Errorf("writeJSONString(%q) produced invalid JSON %s", s, got.String())
		}
	}
}

// TestLuaValueToJSON_SameAsLegacy checks the rewritten serialiser is equivalent
// to the json.Marshal one for every shape a plugin can return: arrays, sparse
// arrays, objects, mixed and exotic keys, cycles, NaN/Inf and non-string
// scalars. Comparison is on the parsed document, because object key order was
// never deterministic (a Lua table ranges over a Go map).
func TestLuaValueToJSON_SameAsLegacy(t *testing.T) {
	shapes := []struct {
		name string
		src  string
	}{
		{"dense array", `return {1,2,3}`},
		{"empty array", `return {}`},
		{"sparse array", `local t={} t[1]="a" t[3]="c" return t`},
		{"nested array", `return {{1,2},{3,{4}}}`},
		{"object", `return {a=1,b="two",c=true}`},
		{"mixed numeric and string keys", `local t={} t[1]="one" t[2]="two" t.k="v" return t`},
		{"zero and negative keys", `local t={} t[0]="zero" t[-1]="neg" t.k="k" return t`},
		{"float and bool keys", `local t={} t[1.5]="f" t[true]="b" return t`},
		{"huge index", `local t={} t[1]="a" t[100000]="big" return t`},
		{"hole then object", `local t={} t[1]="a" t[2]=nil t[3]="c" t.k="d" return t`},
		{"nil values", `local t={} t[1]=nil t[2]="b" t.k=nil t.j="i" return t`},
		{"escaped strings", `return {a="x<y>z&\"q\"", b="tab\there", c="\255 invalid"}`},
		{"nan and inf", `return {nan=0/0, inf=1/0, ninf=-1/0, ok=1.5}`},
		{"big and small numbers", `return {big=1e300, small=1e-300, neg=-0.0, int=7}`},
		{"function value", `return {f=print}`},
		{"table value", `return {t={x=1,y={2,3}}}`},
		{"cycle", `local t={} t.self=t t.n=1 return t`},
		{"shared subtable", `local s={v=1} return {a=s,b=s}`},
		{"deep nesting", `local t={} for i=1,50 do t[i]={n=i,sub={m=i}} end return t`},
		{"string only", `return "just a string"`},
		{"number only", `return 42`},
		{"bool only", `return false`},
		{"nil result", `return nil`},
	}
	for _, c := range shapes {
		t.Run(c.name, func(t *testing.T) {
			L := lua.NewState()
			defer L.Close()
			if err := L.DoString(c.src); err != nil {
				t.Fatal(err)
			}
			v := L.Get(-1)

			var want, got bytes.Buffer
			legacyLuaValueToJSON(&want, v, newLuaConvGuard())
			luaValueToJSON(&got, v)

			if !json.Valid(got.Bytes()) {
				t.Fatalf("output is not valid JSON: %s", got.String())
			}
			var w, g any
			if err := json.Unmarshal(want.Bytes(), &w); err != nil {
				t.Fatalf("legacy output %s is not valid JSON: %v", want.String(), err)
			}
			if err := json.Unmarshal(got.Bytes(), &g); err != nil {
				t.Fatalf("new output %s is not valid JSON: %v", got.String(), err)
			}
			if !reflect.DeepEqual(w, g) {
				t.Errorf("new serialiser disagrees with the json.Marshal one:\n new  %s\n want %s", got.String(), want.String())
			}
		})
	}
}

// TestLuaValueToJSON_RandomTablesMatchesLegacy runs the same comparison over
// randomly built tables, so the array/object decision and the key coverage of
// the rewritten scan are checked far beyond the handcrafted shapes.
func TestLuaValueToJSON_RandomTablesMatchesLegacy(t *testing.T) {
	rnd := rand.New(rand.NewSource(20261223))
	L := lua.NewState()
	defer L.Close()

	for i := 0; i < 300; i++ {
		lit := randomTableLit(rnd, 0)
		src := "return " + lit
		if err := L.DoString(src); err != nil {
			t.Fatalf("building a random table (%s): %v", src, err)
		}
		v := L.Get(-1)
		L.Pop(1)

		var want, got bytes.Buffer
		legacyLuaValueToJSON(&want, v, newLuaConvGuard())
		luaValueToJSON(&got, v)
		if !json.Valid(got.Bytes()) {
			t.Fatalf("random table #%d produced invalid JSON %s (src %s)", i, got.String(), src)
		}
		var w, g any
		if err := json.Unmarshal(want.Bytes(), &w); err != nil {
			t.Fatalf("random table #%d legacy output %s: %v", i, want.String(), err)
		}
		if err := json.Unmarshal(got.Bytes(), &g); err != nil {
			t.Fatalf("random table #%d new output %s: %v", i, got.String(), err)
		}
		if !reflect.DeepEqual(w, g) {
			t.Fatalf("random table #%d disagrees:\n new  %s\n want %s\n src %s", i, got.String(), want.String(), src)
		}
	}
}

// randomTableLit builds a Lua table literal with a random mix of key kinds.
func randomTableLit(rnd *rand.Rand, depth int) string {
	parts := make([]string, 0, 8)
	for i := 0; i < rnd.Intn(9); i++ {
		parts = append(parts, randomKeyLit(rnd)+"="+randomValueLit(rnd, depth))
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func randomKeyLit(rnd *rand.Rand) string {
	switch rnd.Intn(6) {
	case 0:
		return "[" + strconv.Itoa(rnd.Intn(5)+1) + "]"
	case 1:
		return "[" + strconv.Itoa(-rnd.Intn(4)) + "]" // zero and negative index
	case 2:
		return "[1.5]"
	case 3:
		return "[true]"
	case 4:
		return "k" + strconv.Itoa(rnd.Intn(100))
	default:
		return "s" + strconv.Itoa(rnd.Intn(100))
	}
}

func randomValueLit(rnd *rand.Rand, depth int) string {
	switch rnd.Intn(8) {
	case 0:
		return strconv.Itoa(rnd.Intn(200) - 100)
	case 1:
		return "\"text <b>& \\\"q\\\" " + strconv.Itoa(rnd.Intn(1000)) + "\""
	case 2:
		return "true"
	case 3:
		return "false"
	case 4:
		return "nil"
	case 5:
		return strconv.Itoa(rnd.Intn(1000)) + ".5"
	case 6:
		if depth < 2 {
			return "(" + randomTableLit(rnd, depth+1) + ")"
		}
		return "0"
	default:
		return "\"ü中文🎬\""
	}
}
