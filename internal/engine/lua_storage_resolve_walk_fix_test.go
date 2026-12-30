package engine

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// A plugin that keeps its state in mycelium.storage.* resolves a path on every
// call: a task that reads 100 files pays that 100 times. filepath.EvalSymlinks
// has no fast path — it lstats the path one component at a time — so resolving
// the plugin directory again on every call repeats a walk whose result cannot
// have changed between two calls of the same plugin. The plugin directory is
// fixed for the life of the state, so it is resolved once and the per-call cost
// is the walk of the file itself.

// storageWalkState is a storage module rooted at a plugin directory `depth`
// components deep, with data.json inside it.
func storageWalkState(t *testing.T, depth int) (*lua.LState, string) {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < depth; i++ {
		dir = filepath.Join(dir, "d")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "data.json"), []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	L := lua.NewState()
	t.Cleanup(L.Close)
	m := L.NewTable()
	m.RawSetString("storage", buildStorageModule(L, SDKOpts{PluginID: "walk-fix", PluginDir: dir}))
	L.SetGlobal("mycelium", m)
	return L, dir
}

// walkAllocsPerCall is the least TotalAlloc `perRun` iterations of fn cost over
// a few runs, so a stray allocation elsewhere cannot inflate it.
func walkAllocsPerCall(t *testing.T, fn func(), perRun int) uint64 {
	t.Helper()
	best := uint64(^uint64(0))
	for i := 0; i < 5; i++ {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		for j := 0; j < perRun; j++ {
			fn()
		}
		runtime.ReadMemStats(&after)
		if d := after.TotalAlloc - before.TotalAlloc; d < best {
			best = d
		}
	}
	return best / uint64(perRun)
}

func TestStorageResolveDoesNotRewalkThePluginRoot(t *testing.T) {
	// Deep enough that one walk of the plugin directory is a measurable share
	// of a call, shallow enough to stay a plausible plugins/ layout.
	const depth = 8
	L, dir := storageWalkState(t, depth)

	const n = 2000
	script := "for i=1," + strconv.Itoa(n) + " do assert(mycelium.storage.exists('data.json')) end"
	if err := L.DoString(script); err != nil {
		t.Fatal(err) // warm up the chunk and the module
	}

	// The script runs n storage calls, so its allocation is divided by n.
	perCall := walkAllocsPerCall(t, func() {
		if err := L.DoString(script); err != nil {
			t.Fatal(err)
		}
	}, 1) / n
	rootWalk := walkAllocsPerCall(t, func() { filepath.EvalSymlinks(dir) }, n)
	if rootWalk == 0 {
		t.Fatal("EvalSymlinks of the plugin directory allocated nothing: the probe measures nothing")
	}

	// One call may cost the walk of the file (the plugin directory's components
	// included) plus the Lua and os.Stat overhead — never a second walk of the
	// plugin directory. The budget is 1.7 root walks: the re-walking version
	// measures ~2.2x, the resolved-once version ~1.2x.
	if budget := rootWalk * 17 / 10; perCall > budget {
		t.Errorf("mycelium.storage.exists allocated %d bytes per call, budget %d (= one %d-byte walk of the plugin directory) — "+
			"the plugin directory is being resolved again on every storage call", perCall, budget, rootWalk)
	}
	t.Logf("storage.exists: %d B/call, one walk of the plugin directory: %d B (%.2fx)", perCall, rootWalk, float64(perCall)/float64(rootWalk))
}

// ─────────────────────────────────────────────────────────────────────────────
// The check itself must not have moved
// ─────────────────────────────────────────────────────────────────────────────

func TestStorageResolveStillGuardsThePluginDirectory(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.json"), []byte(`{"s":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "subs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.json"), []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	L := lua.NewState()
	defer L.Close()
	var got string
	L.SetGlobal("record", L.NewFunction(func(L *lua.LState) int {
		note := ""
		if v := L.Get(2); v != lua.LNil {
			note = v.String()
		}
		got = L.Get(1).String() + "|" + note
		return 0
	}))
	m := L.NewTable()
	m.RawSetString("storage", buildStorageModule(L, SDKOpts{PluginID: "walk-guard", PluginDir: dir}))
	L.SetGlobal("mycelium", m)

	cases := []struct {
		code string
		want string // recorded "ok|error"
	}{
		{`local v, e = mycelium.storage.read_json("data.json") record(v ~= nil, e)`, "true|"},
		{`local v, e = mycelium.storage.read_json("escape/secret.json") record(v == nil, e ~= nil)`, "true|true"},
		{`local v = mycelium.storage.exists("escape/secret.json") record(v == false, "")`, "true|"},
		{`local e = mycelium.storage.write_json("../out.json", {a=1}) record(e == nil, e ~= nil)`, "false|true"},
		{`local e = mycelium.storage.write_json("subs/x.json", {a=1}) record(e == nil, e)`, "true|"},
		// A file that does not exist yet is judged by its parent directory.
		{`local v, e = mycelium.storage.read_json("subs/never.json") record(v == nil and e == nil, "")`, "true|"},
		{`local v = mycelium.storage.exists("subs/never.json") record(v == false, "")`, "true|"},
		{`local e = mycelium.storage.remove("subs/x.json") record(e == nil, e)`, "true|"},
	}
	for _, c := range cases {
		got = ""
		if err := L.DoString(c.code); err != nil {
			t.Fatalf("%s: %v", c.code, err)
		}
		if got == "" {
			t.Fatalf("%s recorded nothing", c.code)
		}
		if got != c.want {
			t.Errorf("%s recorded %q, want %q", c.code, got, c.want)
		}
	}
}
