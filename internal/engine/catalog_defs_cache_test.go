package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

func defsNamed(names ...string) []LuaCatalogDef {
	out := make([]LuaCatalogDef, len(names))
	for i, n := range names {
		out[i] = LuaCatalogDef{ID: n}
	}
	return out
}

func TestCatalogDefsCache_BusyPoolDoesNotBlock(t *testing.T) {
	c := newCatalogDefsCache()
	c.wait = 50 * time.Millisecond
	manifest := defsNamed("manifest")

	// First call, pool busy (load blocks): the manifest's list, quickly.
	release := make(chan struct{})
	var calls atomic.Int32
	slow := func() ([]LuaCatalogDef, bool) {
		calls.Add(1)
		<-release
		return defsNamed("live_now"), true
	}
	start := time.Now()
	got := c.get("p", "1.0", slow, manifest)
	if time.Since(start) > time.Second || len(got) != 1 || got[0].ID != "manifest" {
		t.Fatalf("busy first call = %v after %s", got, time.Since(start))
	}
	// A second caller meanwhile joins the same refresh (no pile of calls).
	_ = c.get("p", "1.0", slow, manifest)
	if n := calls.Load(); n != 1 {
		t.Fatalf("catalog_list calls = %d, want 1", n)
	}
	close(release)
	time.Sleep(20 * time.Millisecond)

	// The refresh landed: now served from memory without calling Lua.
	fail := func() ([]LuaCatalogDef, bool) { t.Error("load called while fresh"); return nil, false }
	if got := c.get("p", "1.0", fail, manifest); got[0].ID != "live_now" {
		t.Fatalf("after refresh = %v", got)
	}

	// Stale and the pool busy again: the last known list, not the manifest.
	c.now = func() time.Time { return time.Now().Add(time.Minute) }
	block := make(chan struct{})
	defer close(block)
	got = c.get("p", "1.0", func() ([]LuaCatalogDef, bool) { <-block; return nil, false }, manifest)
	if got[0].ID != "live_now" {
		t.Fatalf("stale + busy = %v, want last known", got)
	}
}

func TestCatalogDefsCache_FastLoadAndVersion(t *testing.T) {
	c := newCatalogDefsCache()
	manifest := defsNamed("manifest")
	fast := func() ([]LuaCatalogDef, bool) { return defsNamed("a", "b"), true }
	if got := c.get("p", "1.0", fast, manifest); len(got) != 2 {
		t.Fatalf("fast load = %v", got)
	}
	// A new plugin version doesn't reuse the old list.
	failing := func() ([]LuaCatalogDef, bool) { return nil, false }
	if got := c.get("p", "1.1", failing, manifest); got[0].ID != "manifest" {
		t.Fatalf("new version with failing load = %v, want manifest", got)
	}
}
