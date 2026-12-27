package engine

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// TestIndexBuildKeepsOneCopyPerRecord measures the Go heap a builder holds
// while it accumulates records, through the real Lua binding. Every record is
// stored twice during the build — once as the serialized value, once as the
// dedupe map key — and the key copy is not charged to index.bytes, so building
// a catalog up to maxIndexBytes costs about double the memory the dashboard
// reports. The payload is large next to the per-key bookkeeping, so the bound
// below separates "one copy per record" from "two copies per record".
func TestIndexBuildKeepsOneCopyPerRecord(t *testing.T) {
	t.Cleanup(func() { pluginIndexes.dropPlugin("ix.mem") })
	L := lua.NewState()
	t.Cleanup(L.Close)
	mod := L.NewTable()
	mod.RawSetString("index", buildIndexModule(L, SDKOpts{PluginID: "ix.mem"}))
	L.SetGlobal("mycelium", mod)

	const (
		records = 2000
		filler  = 900 // characters of the repeated field, dwarfing the key cost
	)
	// Exactly what the builder stores for one record (luaToJSON → map →
	// json.Marshal, keys sorted): the memory unit of the measurement.
	sample, err := json.Marshal(map[string]any{
		"filler": strings.Repeat("a", filler),
		"id":     float64(1),
		"title":  "t",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := len(sample)

	// The builder stays reachable through the KEEP global, so the measurement
	// covers the whole construction, dedupe map included.
	build := func() {
		if err := L.DoString(fmt.Sprintf(`
			KEEP = nil
			local filler = string.rep("a", %d)
			KEEP = mycelium.index.builder()
			for i = 1, %d do
				KEEP:add({ id = i, filler = filler, title = "t" }, "k" .. i)
			end
		`, filler, records)); err != nil {
			t.Fatal(err)
		}
		if n := L.GetGlobal("KEEP").(*lua.LUserData).Value.(*indexBuilder); len(n.vals) != records {
			t.Fatalf("records built = %d, want %d", len(n.vals), records)
		}
	}

	build()                       // warm up: compiles the chunk, grows the maps
	L.SetGlobal("KEEP", lua.LNil) // release it, so the baseline holds no builder
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	build()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	L.SetGlobal("KEEP", lua.LNil)

	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	perRecord := float64(retained) / float64(records)
	t.Logf("builder keeps %d B for %d records of %d B: %.0f B/record (%.2fx payload)",
		retained, records, payload, perRecord, perRecord/float64(payload))

	if perRecord > 1.5*float64(payload) {
		t.Errorf("index build keeps %.0f B per %d B record (%.2fx payload): "+
			"each record is held twice, once as the value and once as the dedupe key",
			perRecord, payload, perRecord/float64(payload))
	}
}
