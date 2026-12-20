package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// A whole (manifest) reload replaces the plugin instance through loadPlugin.
// The indexes the previous version built must not survive into the
// replacement, as with the pool-only reload: the new code may index
// differently. Rate limiters are kept: init.lua may set them at load (before
// loadPlugin swaps the plugin in), and a pause after a 429 still applies.
func TestLoadPlugin_WholeReloadDropsIndexesKeepsLimiters(t *testing.T) {
	const id = "t.reload.ix"
	dir := writeTestPlugin(t, hotReloadManifest(id, "v1"), hrInitV1)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}

	// What the first version's code built: one index with stale records and
	// one rate limiter.
	if err := pluginIndexes.put(id, "idx", &luaIndex{
		vals: [][]byte{[]byte(`{"v":"old"}`)},
		keys: map[string][]int32{"k:old": {0}},
	}); err != nil {
		t.Fatal(err)
	}
	pluginLimiters.set(id, "rl", 1, 1)
	if pluginIndexes.get(id, "idx") == nil || pluginLimiters.bucket(id, "rl") == nil {
		t.Fatal("baseline: index or limiter not stored")
	}
	t.Cleanup(func() {
		pluginIndexes.dropPlugin(id)
		pluginLimiters.dropPlugin(id)
	})

	// manifest.yaml changes: the whole reload replaces the plugin via loadPlugin.
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"),
		[]byte(hotReloadManifest(id, "v2")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin (whole reload): %v", err)
	}

	p := hotReloadPlugin(t, m, id)
	if p.Manifest.Version != "v2" {
		t.Fatalf("reloaded manifest version = %q, want v2", p.Manifest.Version)
	}

	// The replacement must not see what the old code built.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	L, release, err := p.Pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pooled state: %v", err)
	}
	defer release()
	if err := L.DoString(`HAS = mycelium.index.has("idx")`); err != nil {
		t.Fatalf("mycelium.index.has: %v", err)
	}
	if L.GetGlobal("HAS") == lua.LTrue {
		t.Error(`after a whole reload mycelium.index.has("idx") must be false (stale index survived)`)
	}
	if pluginIndexes.get(id, "idx") != nil {
		t.Error("a whole reload must drop the reloaded plugin's indexes")
	}
	if pluginLimiters.bucket(id, "rl") == nil {
		t.Error("a whole reload must keep the plugin's rate limiters")
	}
}
