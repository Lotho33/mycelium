package engine

import (
	"fmt"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// The per-index cap documented in docs/plugin-sdk.md (256 MiB) must be
// enforced, not advisory: a plugin that guards add() with pcall — the pattern
// the SDK suggests for optional operations, and what "on failure it stays
// intact and can be republished" invites — keeps adding after a refusal, so a
// refused add must leave the builder untouched and the published index must
// stay inside the cap. The builder is driven to the cap through its own byte
// accounting, so the test does not have to hold 256 MiB of records.
func TestIndex_ByteCapRefusesBeforeStoring(t *testing.T) {
	t.Cleanup(func() { pluginIndexes.dropPlugin("ix.cap") })

	L := indexTestState(t, "ix.cap", t.TempDir())
	runLua(t, L, `
		builder = mycelium.index.builder()
		builder:add({ id = 1, name = "uno" }, "id:1")
	`)
	b, ok := L.GetGlobal("builder").(*lua.LUserData).Value.(*indexBuilder)
	if !ok {
		t.Fatal("builder is not an *indexBuilder")
	}

	b.bytes = maxIndexBytes - 8 // one more record crosses the cap
	beforeBytes, beforeVals := b.bytes, len(b.vals)

	// The refusal must leave every field exactly as it was: a plugin that
	// swallows the error keeps using this builder.
	if err := b.add(`{"id":2,"name":"due"}`, []string{"id:2"}); err == nil {
		t.Fatal("add over the cap returned no error")
	}
	if b.bytes != beforeBytes || len(b.vals) != beforeVals {
		t.Fatalf("refused add mutated the builder: bytes %d → %d, %d → %d records",
			beforeBytes, b.bytes, beforeVals, len(b.vals))
	}

	// 5000 adds whose error is ignored, as under pcall.
	for i := 0; i < 5000; i++ {
		_ = b.add(fmt.Sprintf(`{"id":%d}`, 100+i), []string{"flood"}) // error ignored
	}
	if b.bytes > maxIndexBytes {
		t.Fatalf("after ignored refusals the builder holds %d bytes, cap is %d", b.bytes, maxIndexBytes)
	}
	if len(b.vals) != beforeVals {
		t.Fatalf("after ignored refusals the builder holds %d records, %d were accepted",
			len(b.vals), beforeVals)
	}
	if n := len(b.keys["flood"]); n != 0 {
		t.Fatalf("refused adds appended %d positions under \"flood\"", n)
	}

	// Publishing what was built must land inside the cap.
	L.SetGlobal("cap", lua.LNumber(maxIndexBytes))
	runLua(t, L, `
		local nrec = builder:count()
		local n, err = builder:publish("capped")
		assert(err == nil, tostring(err))
		assert(n == nrec)
		local info = mycelium.index.info("capped")
		assert(info.bytes <= cap, "published " .. info.bytes .. " bytes, cap is " .. cap)
		assert(info.records == nrec)
	`)
	if ix := pluginIndexes.get("ix.cap", "capped"); ix == nil || ix.bytes > maxIndexBytes {
		t.Fatalf("published index of %v bytes, cap is %d bytes", ix.info("capped").Bytes, maxIndexBytes)
	}
}
