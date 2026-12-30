package pileus

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"

	"mycelium/internal/engine"
)

// ids unici per ogni esecuzione (il cache delle liste di cataloghi è globale
// e sopravvive a -count=N).
var slowCatalogSeq atomic.Int64

// loadSlowCatalogPlugin installs a plugin whose catalog_list does not answer
// within catDefsWait: ResolveCatalogDefs then falls back to the manifest.
func loadSlowCatalogPlugin(t *testing.T) string {
	t.Helper()
	id := fmt.Sprintf("t.slowcat%d", slowCatalogSeq.Add(1))
	dir := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: " + id + "\nname: T\npool_size: 1\nentrypoints:\n" +
		"  catalog_list: catalog_list\n  catalog: get_catalog\n"
	src := "function catalog_list() mycelium.sleep(3000) return {} end\n" +
		"function get_catalog(args) return {} end\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin %s: %v", id, err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
	return id
}

// ListPlugins is the home screen: with several plugins whose catalog_list
// doesn't answer, the waits must run in parallel, not one after another.
// Sequentially the home took catDefsWait per plugin (2 s each) and the
// client's deadline ran out while the server was fine.
func TestListPlugins_SlowCatalogListDoesNotAddUp(t *testing.T) {
	const plugins = 3
	for range plugins {
		loadSlowCatalogPlugin(t)
	}
	start := time.Now()
	resp, err := (&MediaHandler{}).ListPlugins(context.Background(), &gen.PluginListRequest{})
	el := time.Since(start)
	if err != nil {
		t.Fatalf("ListPlugins: %v", err)
	}
	if len(resp.Plugins) != plugins {
		t.Fatalf("plugins = %d, want %d", len(resp.Plugins), plugins)
	}
	// Three sequential waits of 2 s would be ~6 s; in parallel it stays at one.
	if el >= 4*time.Second {
		t.Fatalf("ListPlugins ha aspettato %s per %d plugin lenti: le liste dei cataloghi devono essere risolute in parallelo", el, plugins)
	}
}
