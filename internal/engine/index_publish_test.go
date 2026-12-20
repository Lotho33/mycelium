package engine

import "testing"

// A publish that fails (store full) must leave the builder intact: records
// are kept, count() is unchanged, and the same builder can be published once
// a slot is freed. Regression test for publish clearing the builder before
// pluginIndexes.put.
func TestIndex_PublishFailureKeepsBuilder(t *testing.T) {
	t.Cleanup(func() { pluginIndexes.dropPlugin("ix.pub") })
	L := indexTestState(t, "ix.pub", t.TempDir())
	runLua(t, L, `
		for i = 1, 16 do
			local b = mycelium.index.builder(); b:add(1, "k")
			assert(b:publish("i" .. i))
		end

		local b = mycelium.index.builder()
		b:add({ id = 1, name = "uno" }, "id:1")
		b:add({ id = 2, name = "due" }, "id:2")
		assert(b:count() == 2)

		-- store is full: publish must fail and nothing is published
		local n, err = b:publish("one-too-many")
		assert(n == nil and err ~= nil)
		assert(not mycelium.index.has("one-too-many"))

		-- the builder is intact after the failed publish
		assert(b:count() == 2)

		-- free a slot and publish the same builder
		mycelium.index.drop("i1")
		n, err = b:publish("late")
		assert(n == 2 and err == nil)
		assert(mycelium.index.get("late", "id:1").name == "uno")
		assert(mycelium.index.get("late", "id:2").name == "due")

		-- after a successful publish the builder is spent
		local _, again = b:publish("late")
		assert(again ~= nil)
	`)
}
