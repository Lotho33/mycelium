package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A shared module that an entrypoint require()s on demand (init.lua does not
// require it) is loaded inside the call, so the globals it defines are not in
// the baseline snapshot: resetNewGlobals wipes them when the call ends, and
// package.loaded answers the next require() from the cache without re-running
// the file. The second call on the same pooled state then calls a nil.
//
// Regression test for LuaPool.newState preloading every shared module eagerly,
// next to the plugin's own modules.
func TestLuaPool_SharedModuleRequiredInsideACallSurvivesTheNextCall(t *testing.T) {
	root := t.TempDir()
	sharedDir := filepath.Join(root, "shared")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "helper.lua"),
		[]byte(`
			function helper_greet() return "ciao dal shared" end
		`), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := writeTestPlugin(t,
		"id: t.lazyreq\nname: T\ndirect_egress: true\npool_size: 1\nentrypoints:\n  probe: probe\n",
		`function probe(args)
		   local mod = require("helper")
		   return { greet = helper_greet(), mod = tostring(mod ~= nil) }
		 end`)

	m := newTestManager(t)
	// loadPlugin only wires pluginsRoot/shared as the pool's sharedDirs.
	m.pluginsRoot = root
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}

	call := func() string {
		raw, err := m.CallEntrypointJSON("t.lazyreq", "probe", nil, "")
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		var out struct {
			Greet string `json:"greet"`
			Mod   string `json:"mod"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		if out.Mod != "true" {
			t.Fatalf("require(\"helper\") returned nothing: %s", raw)
		}
		return out.Greet
	}

	// pool_size: 1 → the same LState serves every call, so the globals wiped
	// after call 1 must still be there for call 2.
	for i := 1; i <= 3; i++ {
		if got := call(); got != "ciao dal shared" {
			t.Fatalf("call %d: helper_greet() = %q, want %q", i, got, "ciao dal shared")
		}
	}
}
