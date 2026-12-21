package engine

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestCatalogDefsCache_StaleServedWhileRefreshing: a known list of the same
// version is returned at once while the refresh runs in the background. The
// old behaviour made every caller of ListPlugins wait catDefsWait per plugin,
// so the waits added up (1045 ms for one call).
func TestCatalogDefsCache_StaleServedWhileRefreshing(t *testing.T) {
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(base.UnixNano())
	c := newCatalogDefsCache()
	c.now = func() time.Time { return time.Unix(0, clock.Load()) }
	c.wait = 100 * time.Millisecond
	manifest := defsNamed("manifest")

	// A valid list, aged past catDefsFresh.
	first := func() ([]LuaCatalogDef, bool) { return defsNamed("old"), true }
	if got := c.get("p", "1.0", first, manifest); got[0].ID != "old" {
		t.Fatalf("populate = %v, want old", got)
	}
	clock.Store(base.Add(time.Minute).UnixNano())

	// (a) 10 concurrent callers of a stale list: the old list, immediately,
	// and exactly one refresh started.
	release := make(chan struct{})
	var calls atomic.Int32
	slow := func() ([]LuaCatalogDef, bool) {
		calls.Add(1)
		<-release
		return defsNamed("new"), true
	}
	const callers = 10
	var wg sync.WaitGroup
	elapsed := make([]time.Duration, callers)
	seen := make([]string, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			got := c.get("p", "1.0", slow, manifest)
			elapsed[i] = time.Since(start)
			if len(got) == 1 {
				seen[i] = got[0].ID
			}
		}(i)
	}
	wg.Wait()
	for i := range callers {
		if seen[i] != "old" {
			t.Fatalf("caller %d = %q, want old", i, seen[i])
		}
		if elapsed[i] >= 50*time.Millisecond {
			t.Fatalf("caller %d waited %s for a stale list, want < 50 ms", i, elapsed[i])
		}
	}
	deadline := time.Now().Add(time.Second)
	for calls.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("catalog_list calls = %d, want 1", n)
	}

	// (b) once the refresh lands, the new list is served.
	close(release)
	fail := func() ([]LuaCatalogDef, bool) {
		t.Error("load called while the entry is fresh")
		return nil, false
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := c.get("p", "1.0", fail, manifest); len(got) == 1 && got[0].ID == "new" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the new list never reached the cache")
}

// TestCatalogDefsCache_NoEntryWaitsThenFallsBack: with nothing known about
// that version the caller still waits c.wait, then the manifest's list.
func TestCatalogDefsCache_NoEntryWaitsThenFallsBack(t *testing.T) {
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	c := newCatalogDefsCache()
	c.now = func() time.Time { return base }
	c.wait = 100 * time.Millisecond
	manifest := defsNamed("manifest")
	block := make(chan struct{})
	defer close(block)
	var calls atomic.Int32
	busy := func() ([]LuaCatalogDef, bool) {
		calls.Add(1)
		<-block
		return nil, false
	}

	// (c) no entry at all.
	start := time.Now()
	got := c.get("q", "1.0", busy, manifest)
	elapsed := time.Since(start)
	if len(got) != 1 || got[0].ID != "manifest" {
		t.Fatalf("no entry = %v, want manifest", got)
	}
	if elapsed < c.wait {
		t.Fatalf("no entry returned after %s, want >= %s", elapsed, c.wait)
	}

	// (d) an entry of another version is not reusable: same behaviour.
	start = time.Now()
	got = c.get("p", "1.0", busy, manifest)
	elapsed = time.Since(start)
	if len(got) != 1 || got[0].ID != "manifest" {
		t.Fatalf("other version = %v, want manifest", got)
	}
	if elapsed < c.wait {
		t.Fatalf("other version returned after %s, want >= %s", elapsed, c.wait)
	}
}
