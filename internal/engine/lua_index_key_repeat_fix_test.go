package engine

import (
	"testing"
)

// TestIndexRepeatUnderKeyNotDuplicated covers a builder that merges two
// overlapping feeds: a record both feeds carry is added under "all" a second
// time, after other records went under that key. add() compared the record
// with the key's last position only, so the repeat was appended: get_all
// returned it twice and index.bytes charged a position for it.
func TestIndexRepeatUnderKeyNotDuplicated(t *testing.T) {
	t.Cleanup(func() { pluginIndexes.dropPlugin("ix.dup") })
	L := indexTestState(t, "ix.dup", t.TempDir())
	runLua(t, L, `
		local b = mycelium.index.builder()
		for id = 1, 3 do b:add({ id = id }, "all") end   -- feed1: 1, 2, 3
		b:add({ id = 2 }, "all")                          -- feed2, already in
		b:add({ id = 4 }, "all")                          -- feed2, new
		assert(b:count() == 4)
		local n, err = b:publish("cat")
		assert(n == 4 and err == nil, tostring(n) .. " " .. tostring(err))
		local all = mycelium.index.get_all("cat", "all")
		assert(#all == 4, "get_all returned " .. #all .. " values for 4 distinct records")
		for i = 1, 4 do
			assert(all[i].id == i, "position " .. i .. " holds id " .. tostring(all[i].id))
		end
	`)
	ix := pluginIndexes.get("ix.dup", "cat")
	if got := ix.keys["all"]; len(got) != 4 {
		t.Fatalf("positions under 'all' = %v, want 4", got)
	}

	// The same four records merged from one feed cost the same as merged from
	// two overlapping ones: no position is charged twice.
	plain := indexTestState(t, "ix.dup", t.TempDir())
	runLua(t, plain, `
		local b = mycelium.index.builder()
		for id = 1, 4 do b:add({ id = id }, "all") end
		local n, err = b:publish("cat")
		assert(n == 4 and err == nil, tostring(n) .. " " .. tostring(err))
	`)
	want := pluginIndexes.get("ix.dup", "cat").bytes
	if ix.bytes != want {
		t.Errorf("index.bytes = %d for the overlapping merge, %d for the same records in one feed", ix.bytes, want)
	}
}

// TestIndexRepeatUnderKeyAfterOtherKeys checks the repeat under a key whose
// last position is a different record, and the repeat listed twice in one add.
func TestIndexRepeatUnderKeyAfterOtherKeys(t *testing.T) {
	t.Cleanup(func() { pluginIndexes.dropPlugin("ix.dup2") })
	L := indexTestState(t, "ix.dup2", t.TempDir())
	runLua(t, L, `
		local b = mycelium.index.builder()
		b:add("A", "x")
		b:add("B", "x", "y")
		b:add("A", "x", "y")   -- repeat of A under x and y
		b:add("C", "y", "y")   -- same key twice in one add
		local n, err = b:publish("cat")
		assert(n == 3 and err == nil, tostring(n) .. " " .. tostring(err))
		assert(#mycelium.index.get_all("cat", "x") == 2)
		assert(#mycelium.index.get_all("cat", "y") == 3)
		local y = mycelium.index.get_all("cat", "y")
		assert(y[1] == "B" and y[2] == "A" and y[3] == "C")
	`)
	ix := pluginIndexes.get("ix.dup2", "cat")
	if got := ix.keys["y"]; len(got) != 3 {
		t.Fatalf("positions under 'y' = %v, want 3", got)
	}
}

// TestIndexRepeatOfRecordAddedAfterFirstRepeat: a record first listed after
// the key's first repeat, then repeated itself, is still listed once.
func TestIndexRepeatOfRecordAddedAfterFirstRepeat(t *testing.T) {
	t.Cleanup(func() { pluginIndexes.dropPlugin("ix.dup3") })
	L := indexTestState(t, "ix.dup3", t.TempDir())
	runLua(t, L, `
		local b = mycelium.index.builder()
		for _, v in ipairs({ "A", "B", "A", "C", "D", "C" }) do b:add(v, "all") end
		local n, err = b:publish("cat")
		assert(n == 4 and err == nil, tostring(n) .. " " .. tostring(err))
		local all = mycelium.index.get_all("cat", "all")
		assert(#all == 4, "get_all returned " .. #all .. " values for 4 records")
	`)
}
