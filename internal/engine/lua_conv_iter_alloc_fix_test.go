package engine

import (
	"math"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// luaToGo and luaToJSON walked every table twice with LTable.ForEach: once to
// decide array vs object and once to fill the result. ForEach builds a fresh
// boxed LValue for each key (LString(k) out of the string map, LNumber(i+1) out
// of the array part), so both passes paid one allocation per entry even though
// the first pass throws the key away and the second only calls k.String() on
// it. That is ~3 allocs per entry on the conversion path every index.add,
// json.stringify, storage.write_json and cache.remember call goes through,
// against ~1 alloc per entry for the Next-based writer luaTableToJSON.
//
// The table below is the shape those calls see most: 2500 entries keyed by
// string. The ForEach version measured 3.01 allocs/entry, the Next one 1.01.
const convAllocSrc = `
local n = 2500
local out = {}
for i = 1, n do out["k" .. i] = i end
return out
`

func convAllocTable(t *testing.T) *lua.LTable {
	t.Helper()
	L := lua.NewState()
	defer L.Close()
	if err := L.DoString(convAllocSrc); err != nil {
		t.Fatal(err)
	}
	tbl, ok := L.Get(-1).(*lua.LTable)
	if !ok {
		t.Fatalf("table is %T, want *lua.LTable", L.Get(-1))
	}
	return tbl
}

// The conversion must not allocate a boxed key per entry: walking the table
// with Next hands back the key object the table already stores. Budget 2
// allocs/entry sits between the 3.01 of the ForEach version and the 1.01 of
// the Next one, and covers the result map's own allocations.
func TestLuaConvIterationDoesNotBoxKeys(t *testing.T) {
	tbl := convAllocTable(t)
	const entries = 2500

	t.Run("luaToGo", func(t *testing.T) {
		allocs := testing.AllocsPerRun(30, func() { luaToGo(tbl) })
		if per := allocs / entries; per > 2.0 {
			t.Errorf("luaToGo cost %.0f allocs for %d entries (%.2f/entry), budget 2.00 — "+
				"the two ForEach passes are still boxing a key per entry", allocs, entries, per)
		}
	})
	t.Run("luaToJSON", func(t *testing.T) {
		allocs := testing.AllocsPerRun(30, func() { luaToJSON(tbl) })
		if per := allocs / entries; per > 2.0 {
			t.Errorf("luaToJSON cost %.0f allocs for %d entries (%.2f/entry), budget 2.00 — "+
				"the two ForEach passes are still boxing a key per entry", allocs, entries, per)
		}
	})
}

// A catalog-shaped result (an array of item tables) is what index.add and
// storage.write_json actually hand over. The outer array part still boxes its
// indices, so the budget is looser than the flat case; the item tables, which
// are the bulk of the keys, must not.
func TestLuaConvIterationNestedCatalogAllocs(t *testing.T) {
	L := lua.NewState()
	defer L.Close()
	if err := L.DoString(`
local n = 2500
local out = {}
for i = 1, n do out[i] = {id = "item_" .. i, title = "t", year = 2000 + i, ok = true} end
return out
`); err != nil {
		t.Fatal(err)
	}
	tbl := L.Get(-1).(*lua.LTable)
	const entries = 2500

	for _, c := range []struct {
		name string
		run  func()
	}{
		{"luaToGo", func() { luaToGo(tbl) }},
		{"luaToJSON", func() { luaToJSON(tbl) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(30, c.run)
			// 6.00/entry measured after the fix (14.00 before): 2500 boxed array
			// indices for the outer pass plus the result containers, and nothing
			// for the 10.000 item keys.
			if per := allocs / entries; per > 9.0 {
				t.Errorf("%s cost %.0f allocs for a 2500-item catalog (%.2f/entry), budget 9.00", c.name, allocs, per)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The Next-based walk must convert exactly what the ForEach one did
// ─────────────────────────────────────────────────────────────────────────────

// legacyLuaToGo is the converter as it was, with the two ForEach passes. It is
// the reference the new code is compared against, so it must not be "improved"
// along with the production code.
func legacyLuaToGo(v lua.LValue, g *luaConvGuard) any {
	switch val := v.(type) {
	case *lua.LNilType:
		return nil
	case lua.LBool:
		return bool(val)
	case lua.LNumber:
		return float64(val)
	case lua.LString:
		return string(val)
	case *lua.LTable:
		if !g.enter(val) {
			return nil
		}
		defer g.leave(val)
		return legacyLuaTableToGo(val, g)
	default:
		return v.String()
	}
}

func legacyLuaTableToGo(t *lua.LTable, g *luaConvGuard) any {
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
		arr := make([]any, 0, maxIdx)
		for i := 1; i <= maxIdx; i++ {
			arr = append(arr, legacyLuaToGo(t.RawGetInt(i), g))
		}
		return arr
	}
	m := make(map[string]any)
	t.ForEach(func(k, v lua.LValue) {
		m[k.String()] = legacyLuaToGo(v, g)
	})
	return m
}

// legacyLuaToJSON is the JSON-side converter as it was: json-shaped result,
// two ForEach passes and the sparse-array bound.
func legacyLuaToJSON(v lua.LValue, g *luaConvGuard) any {
	switch val := v.(type) {
	case *lua.LNilType:
		return nil
	case lua.LBool:
		return bool(val)
	case lua.LNumber:
		if f := float64(val); !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
		return nil
	case lua.LString:
		return string(val)
	case *lua.LTable:
		if !g.enter(val) {
			return nil
		}
		defer g.leave(val)
		isArray := true
		maxN, count := 0, 0
		val.ForEach(func(k, _ lua.LValue) {
			count++
			if n, ok := k.(lua.LNumber); ok && float64(n) == float64(int(n)) && int(n) > 0 {
				if int(n) > maxN {
					maxN = int(n)
				}
			} else {
				isArray = false
			}
		})
		if isArray && maxN > 0 && maxN <= 2*count {
			arr := make([]any, maxN)
			for i := 1; i <= maxN; i++ {
				arr[i-1] = legacyLuaToJSON(val.RawGetInt(i), g)
			}
			return arr
		}
		obj := make(map[string]any)
		val.ForEach(func(k, v lua.LValue) {
			obj[k.String()] = legacyLuaToJSON(v, g)
		})
		return obj
	default:
		return nil
	}
}

func TestLuaConvIterationMatchesLegacyForEach(t *testing.T) {
	shapes := []struct {
		name string
		src  string
	}{
		{"dense array", `return {1,2,3}`},
		{"empty table", `return {}`},
		{"sparse array", `local t={} t[1]="a" t[3]="c" return t`},
		{"nested array", `return {{1,2},{3,{4}}}`},
		{"object", `return {a=1,b="two",c=true}`},
		{"mixed numeric and string keys", `local t={} t[1]="one" t[2]="two" t.k="v" return t`},
		{"zero and negative keys", `local t={} t[0]="zero" t[-1]="neg" t.k="k" return t`},
		{"float and bool keys", `local t={} t[1.5]="f" t[true]="b" return t`},
		{"huge index", `local t={} t[1]="a" t[100000]="big" return t`},
		{"hole then object", `local t={} t[1]="a" t[2]=nil t[3]="c" t.k="d" return t`},
		{"nil values", `local t={} t[1]=nil t[2]="b" t.k=nil t.j="i" return t`},
		{"key deleted after being set", `local t={} t.a="x" t.a=nil t.b="y" t.c="z" return t`},
		{"key set after being deleted", `local t={} t.a="x" t.b="y" t.a=nil t.c="z" return t`},
		{"table emptied then refilled", `local t={} t.a=1 t.b=2 t={} t.c=3 return t`},
		{"many string keys", `local t={} for i=1,50 do t["k"..i]=i end return t`},
		{"array then many keys", `local t={} for i=1,20 do t[i]=i end for i=1,50 do t["k"..i]=i end return t`},
		{"nan and inf", `return {nan=0/0, inf=1/0, ninf=-1/0, ok=1.5}`},
		{"function value", `return {f=print}`},
		{"table value", `return {t={x=1,y={2,3}}}`},
		{"cycle", `local t={} t.self=t t.n=1 return t`},
		{"shared subtable", `local s={v=1} return {a=s,b=s}`},
		{"deep nesting", `local t={} for i=1,50 do t[i]={n=i,sub={m=i}} end return t`},
		{"string only", `return "just a string"`},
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

			wantGo := legacyLuaToGo(v, newLuaConvGuard())
			gotGo := luaToGoGuarded(v, newLuaConvGuard())
			if !convEqual(wantGo, gotGo) {
				t.Errorf("luaToGo disagrees with the ForEach version:\n got %#v\nwant %#v", gotGo, wantGo)
			}

			wantJSON := legacyLuaToJSON(v, newLuaConvGuard())
			gotJSON := luaToJSONGuarded(v, newLuaConvGuard())
			if !convEqual(wantJSON, gotJSON) {
				t.Errorf("luaToJSON disagrees with the ForEach version:\n got %#v\nwant %#v", gotJSON, wantJSON)
			}
		})
	}
}

// TestLuaConvIterationRandomTablesMatchesLegacyForEach runs the same comparison
// over randomly built tables, so the key coverage of the Next walk — array
// part, string map and hash map, including keys whose value was set to nil — is
// checked well beyond the handcrafted shapes.
func TestLuaConvIterationRandomTablesMatchesLegacyForEach(t *testing.T) {
	rnd := rand.New(rand.NewSource(20261225))
	L := lua.NewState()
	defer L.Close()

	for i := 0; i < 300; i++ {
		src := "return " + convRandomTableLit(rnd, 0)
		if err := L.DoString(src); err != nil {
			t.Fatalf("building a random table (%s): %v", src, err)
		}
		v := L.Get(-1)

		wantGo := legacyLuaToGo(v, newLuaConvGuard())
		gotGo := luaToGoGuarded(v, newLuaConvGuard())
		if !convEqual(wantGo, gotGo) {
			t.Fatalf("random table #%d luaToGo disagrees:\n got %#v\nwant %#v\nsrc %s", i, gotGo, wantGo, src)
		}

		wantJSON := legacyLuaToJSON(v, newLuaConvGuard())
		gotJSON := luaToJSONGuarded(v, newLuaConvGuard())
		if !convEqual(wantJSON, gotJSON) {
			t.Fatalf("random table #%d luaToJSON disagrees:\n got %#v\nwant %#v\nsrc %s", i, gotJSON, wantJSON, src)
		}
		L.Pop(1)
	}
}

func convRandomTableLit(rnd *rand.Rand, depth int) string {
	parts := make([]string, 0, 8)
	for i := 0; i < rnd.Intn(12); i++ {
		parts = append(parts, convRandomKeyLit(rnd)+"="+convRandomValueLit(rnd, depth))
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func convRandomKeyLit(rnd *rand.Rand) string {
	switch rnd.Intn(8) {
	case 0:
		return "[" + strconv.Itoa(rnd.Intn(6)+1) + "]"
	case 1:
		return "[" + strconv.Itoa(-rnd.Intn(4)) + "]" // zero and negative index
	case 2:
		return "[1.5]"
	case 3:
		return "[true]"
	case 4:
		return "[2.0]" // an integer-valued float key lands in the array part
	case 5:
		return "k" + strconv.Itoa(rnd.Intn(100))
	case 6:
		return "s" + strconv.Itoa(rnd.Intn(100))
	default:
		return "[" + strconv.Itoa(rnd.Intn(20)+1) + " + 0]" // same key twice
	}
}

func convRandomValueLit(rnd *rand.Rand, depth int) string {
	switch rnd.Intn(9) {
	case 0:
		return strconv.Itoa(rnd.Intn(200) - 100)
	case 1:
		return "\"text \" .. " + strconv.Itoa(rnd.Intn(1000))
	case 2:
		return "true"
	case 3:
		return "nil" // a key whose value is nil is not an entry at all
	case 4:
		return strconv.Itoa(rnd.Intn(1000)) + ".5"
	case 5:
		return "0/0" // NaN, which luaToGo keeps and luaToJSON drops
	case 6:
		if depth < 2 {
			return "(" + convRandomTableLit(rnd, depth+1) + ")"
		}
		return "0"
	default:
		return "\"ü中文🎬\""
	}
}

// convEqual compares two converted values. reflect.DeepEqual reports two NaNs
// as different, which would fail the comparison on values the conversion never
// touched.
func convEqual(a, b any) bool {
	if f, ok := a.(float64); ok {
		if g, ok := b.(float64); ok {
			return (math.IsNaN(f) && math.IsNaN(g)) || f == g
		}
		return false
	}
	if m, ok := a.(map[string]any); ok {
		n, ok := b.(map[string]any)
		if !ok || len(m) != len(n) {
			return false
		}
		for k, v := range m {
			w, ok := n[k]
			if !ok || !convEqual(v, w) {
				return false
			}
		}
		return true
	}
	if s, ok := a.([]any); ok {
		u, ok := b.([]any)
		if !ok || len(s) != len(u) {
			return false
		}
		for i := range s {
			if !convEqual(s[i], u[i]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}
