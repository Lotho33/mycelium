package engine

import lua "github.com/yuin/gopher-lua"

// Limits for converting plugin-returned Lua tables to Go/JSON: a
// self-referencing table would recurse until the stack overflows (fatal),
// and shared subtables can expand exponentially. Real payloads stay far
// below both.
const (
	maxLuaConvDepth = 200
	maxLuaConvNodes = 2_000_000

	// Ceiling on the JSON of a single entrypoint result. Counting tables is
	// not enough: a few very long strings pass every table limit and serialise
	// to tens of megabytes, which the caller copies per waiter and the read
	// cache keeps for 30s. Same order as the SDK's own response cap.
	maxLuaResultJSONBytes = 32 << 20
)

// luaConvGuard tracks the tables on the current conversion path (cycles) and
// the total number of tables visited (DAG blow-up). A table it refuses is
// converted as nil/null instead.
type luaConvGuard struct {
	onPath map[*lua.LTable]bool
	nodes  int

	// bytes is the JSON written so far, charged by the JSON path only; the
	// Go conversion never charges it, so its cap never fires there.
	bytes int
}

func newLuaConvGuard() *luaConvGuard {
	return &luaConvGuard{onPath: make(map[*lua.LTable]bool)}
}

// enter reports whether t may be converted; on true the caller must call
// leave(t) once done with it.
func (g *luaConvGuard) enter(t *lua.LTable) bool {
	if g.onPath[t] || len(g.onPath) >= maxLuaConvDepth || g.nodes >= maxLuaConvNodes {
		return false
	}
	g.nodes++
	g.onPath[t] = true
	return true
}

func (g *luaConvGuard) leave(t *lua.LTable) { delete(g.onPath, t) }

// overJSON reports whether the JSON path has already written past the cap, so
// the caller can stop appending instead of growing the result further.
func (g *luaConvGuard) overJSON() bool { return g.bytes > maxLuaResultJSONBytes }

// chargeJSON records how much JSON the buffer holds now (w.Len()), which is
// all the JSON path needs to know about its own size.
func (g *luaConvGuard) chargeJSON(wLen int) { g.bytes = wLen }
