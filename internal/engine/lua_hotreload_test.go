package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Hot reload is exercised end to end without any external service: plugins
// are real directories with real manifest.yaml/init.lua files, and the
// watchers run in goroutines driven by fsnotify events (or, where that path
// is not what is under test, by the mtime polling fallback). The observable
// effects of a reload are the ones production relies on:
//   - a pool reload swaps in states running the new init.lua (a top-level
//     global changes value);
//   - a whole (manifest) reload replaces the plugin instance in the manager;
//   - every successful pool reload drops the plugin's indexes, so an index
//     that survives proves no reload ran.

const (
	hrInitV1 = "marker = \"v1\"\nfunction probe() return {} end\n"
	hrInitV2 = "marker = \"v2\"\nfunction probe() return {} end\n"
)

// hotReloadManifest is a minimal valid manifest for the hot-reload tests:
// direct_egress (no VPN warning), pool_size 1 (one state to inspect).
func hotReloadManifest(id, version string) string {
	return fmt.Sprintf(`id: %s
name: T
version: %s
direct_egress: true
pool_size: 1
entrypoints:
  probe: probe
`, id, version)
}

// hotReloadPlugin fetches a loaded plugin under the manager's lock.
func hotReloadPlugin(t *testing.T, m *LuaPluginManager, id string) *LuaPlugin {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.plugins[id]
	if !ok {
		t.Fatalf("plugin %q not loaded", id)
	}
	return p
}

// hotReloadGlobal borrows a pooled state and reads a top-level global: the
// value the CURRENT generation of states was built with.
func hotReloadGlobal(p *LuaPlugin, name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	L, release, err := p.Pool.Acquire(ctx)
	if err != nil {
		return "<acquire: " + err.Error() + ">"
	}
	defer release()
	return L.GetGlobal(name).String()
}

// waitForHotReload polls cond every 25ms until true or the timeout ends:
// reloads are asynchronous, so tests wait on their effect, never on a fixed
// guess of when the watcher fires.
func waitForHotReload(what string, timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// bumpFileUntilReload re-applies a change to path until cond is true: each
// round of the wait rewrites the file and pushes its mtime one step further
// into the future (os.Chtimes), then sleeps past hotReloadDebounce so the
// watcher's debounce can fire between rounds.
//
// The watcher starts asynchronously after loadPlugin and takes its change
// reference when it starts, so a single write made before that moment falls
// inside the reference and is never seen (fsnotify misses events that arrive
// before watcher.Add; the polling fallback stamps what is already there).
// Re-stamping with an ever-newer mtime each round makes the change visible
// on both paths no matter when the watcher started.
func bumpFileUntilReload(t *testing.T, path string, content []byte, cond func() bool, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	stamp := time.Now().Add(time.Minute) // ahead of any reference read at wall time
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatalf("rewrite %s: %v", path, err)
		}
		stamp = stamp.Add(time.Second) // never equal to a previously taken reference
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatalf("stamp %s: %v", path, err)
		}
		time.Sleep(hotReloadDebounce + 200*time.Millisecond)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// luaFilesStamp — the .lua fingerprint the polling watcher compares
// ─────────────────────────────────────────────────────────────────────────────

// The stamp is the latest mtime among dir's .lua files: non-.lua files and
// directories are ignored, an empty or missing directory stamps zero.
func TestLuaFilesStamp(t *testing.T) {
	dir := t.TempDir()
	if got := luaFilesStamp(dir); !got.IsZero() {
		t.Errorf("stamp of an empty dir = %v, want zero time", got)
	}
	if got := luaFilesStamp(filepath.Join(dir, "nope")); !got.IsZero() {
		t.Errorf("stamp of a missing dir = %v, want zero time", got)
	}

	now := time.Now()
	// write drops a file whose mtime is set `age` in the past.
	write := func(name string, age time.Duration) time.Time {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x = 1"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-age)
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
		return mt
	}
	write("old.lua", 10*time.Minute)
	write("newer.lua", 5*time.Minute)
	latest := write("latest.lua", 1*time.Minute)
	write("notes.txt", 0)               // newer than every .lua, but not a module
	write("helper.txt", 30*time.Second) // same name shape, wrong extension
	if err := os.MkdirAll(filepath.Join(dir, "nested.lua"), 0o755); err != nil {
		t.Fatal(err) // a directory named like a module must not count
	}

	if got := luaFilesStamp(dir); !got.Equal(latest) {
		t.Errorf("stamp = %v, want %v (the latest .lua mtime)", got, latest)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// hotReload — applying one change: pool-only vs whole plugin
// ─────────────────────────────────────────────────────────────────────────────

// A pool-only reload re-reads init.lua, serves the new code, and drops the
// plugin's indexes (the new code may index differently); it is not a whole
// reload.
func TestHotReload_PoolReloadServesNewCodeAndDropsIndexes(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(script, []byte(hrInitV1), 0o644); err != nil {
		t.Fatal(err)
	}
	pool, err := NewLuaPool(1, script, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := &LuaPlugin{
		Manifest: LuaManifest{ID: "t.hr.pool"},
		Dir:      dir,
		Pool:     pool,
		stopHR:   make(chan struct{}),
	}
	if err := pluginIndexes.put(p.Manifest.ID, "idx", &luaIndex{}); err != nil {
		t.Fatal(err)
	}
	if pluginIndexes.get(p.Manifest.ID, "idx") == nil {
		t.Fatal("index not stored")
	}

	if err := os.WriteFile(script, []byte(hrInitV2), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newTestManager(t)
	if whole := m.hotReload(p, false); whole {
		t.Error("a pool-only reload must report whole=false")
	}
	if pluginIndexes.get(p.Manifest.ID, "idx") != nil {
		t.Error("indexes of the reloaded plugin must be dropped")
	}
	if got := hotReloadGlobal(p, "marker"); got != "v2" {
		t.Errorf("marker after reload = %q, want v2", got)
	}
}

// A reload of a broken script fails (logged, whole=false) and the pool keeps
// serving the old code — hot reload must not brick a plugin mid-edit.
func TestHotReload_BrokenScriptKeepsOldStates(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(script, []byte(hrInitV1), 0o644); err != nil {
		t.Fatal(err)
	}
	pool, err := NewLuaPool(1, script, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := &LuaPlugin{
		Manifest: LuaManifest{ID: "t.hr.broken"},
		Dir:      dir,
		Pool:     pool,
		stopHR:   make(chan struct{}),
	}

	if err := os.WriteFile(script, []byte("this is not lua (("), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newTestManager(t)
	if whole := m.hotReload(p, false); whole {
		t.Error("a failed reload must report whole=false")
	}
	if got := hotReloadGlobal(p, "marker"); got != "v1" {
		t.Errorf("marker after a failed reload = %q, want v1 (old code must keep serving)", got)
	}
}

// A manifest change reloads the whole plugin: LoadPlugin runs, the manager
// swaps in a fresh instance carrying the new manifest, whole=true.
func TestHotReload_ManifestReloadReplacesPlugin(t *testing.T) {
	dir := writeTestPlugin(t, hotReloadManifest("t.hr.manifest", "v1"), hrInitV1)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	p1 := hotReloadPlugin(t, m, "t.hr.manifest")

	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"),
		[]byte(hotReloadManifest("t.hr.manifest", "v2")), 0o644); err != nil {
		t.Fatal(err)
	}

	if whole := m.hotReload(p1, true); !whole {
		t.Fatal("a manifest reload must report whole=true")
	}
	p2 := hotReloadPlugin(t, m, "t.hr.manifest")
	if p2 == p1 {
		t.Error("a whole reload must replace the plugin instance")
	}
	if p2.Manifest.Version != "v2" {
		t.Errorf("reloaded manifest version = %q, want v2", p2.Manifest.Version)
	}
}

// A whole reload whose LoadPlugin fails (init.lua gone) keeps the plugin that
// was loaded: hot reload must not unload a plugin over a bad edit.
func TestHotReload_FailedManifestReloadKeepsPlugin(t *testing.T) {
	dir := writeTestPlugin(t, hotReloadManifest("t.hr.badmanifest", "v1"), hrInitV1)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	p1 := hotReloadPlugin(t, m, "t.hr.badmanifest")

	if err := os.Remove(filepath.Join(dir, "init.lua")); err != nil {
		t.Fatal(err)
	}

	if whole := m.hotReload(p1, true); whole {
		t.Error("a failed whole reload must report whole=false")
	}
	if got := hotReloadPlugin(t, m, "t.hr.badmanifest"); got != p1 {
		t.Error("a failed whole reload must leave the loaded plugin untouched")
	}
}

// hotReload is guarded: a panic inside a reload (here: a nil pool, standing
// in for anything that blows up in VM setup) is logged and reported as a
// failure — it must not propagate to the watcher goroutine.
func TestHotReload_PanicDoesNotPropagate(t *testing.T) {
	m := newTestManager(t)
	p := &LuaPlugin{Manifest: LuaManifest{ID: "t.hr.panic"}} // Pool: nil
	if whole := m.hotReload(p, false); whole {
		t.Error("hotReload with a nil pool must not report whole=true")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// watchHotReload — the fsnotify watcher (debounced, filtered)
// ─────────────────────────────────────────────────────────────────────────────

// Closing stopHR (what UnloadPlugin/Shutdown does) ends the watcher.
func TestWatchHotReload_StopsWhenPluginUnloaded(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(script, []byte(hrInitV1), 0o644); err != nil {
		t.Fatal(err)
	}
	pool, err := NewLuaPool(1, script, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := &LuaPlugin{
		Manifest: LuaManifest{ID: "t.hr.stop"},
		Dir:      dir,
		Pool:     pool,
		stopHR:   make(chan struct{}),
	}
	m := newTestManager(t)

	done := make(chan struct{})
	go func() { defer close(done); m.watchHotReload(p) }()
	close(p.stopHR)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watchHotReload did not return after stopHR closed")
	}
}

// Through loadPlugin (which starts the watcher): editing init.lua reloads the
// pool — the pooled states end up running the new code.
func TestWatchHotReload_LuaChangeReloadsPool(t *testing.T) {
	dir := writeTestPlugin(t, hotReloadManifest("t.hr.watchlua", "v1"), hrInitV1)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	p := hotReloadPlugin(t, m, "t.hr.watchlua")
	if got := hotReloadGlobal(p, "marker"); got != "v1" {
		t.Fatalf("baseline marker = %q, want v1", got)
	}

	// The watcher may not have started yet when the change is applied, so
	// re-stamp init.lua on every round of the wait until the reload lands.
	if !bumpFileUntilReload(t, filepath.Join(dir, "init.lua"), []byte(hrInitV2), func() bool {
		return hotReloadGlobal(p, "marker") == "v2"
	}, 6*time.Second) {
		t.Fatal("watchHotReload did not reload the pool after a .lua change")
	}
}

// Through loadPlugin: editing manifest.yaml reloads the whole plugin — the
// manager ends up with a fresh instance carrying the new manifest.
func TestWatchHotReload_ManifestChangeReloadsWholePlugin(t *testing.T) {
	dir := writeTestPlugin(t, hotReloadManifest("t.hr.watchman", "v1"), hrInitV1)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	p1 := hotReloadPlugin(t, m, "t.hr.watchman")

	// The watcher may not have started yet when the change is applied, so
	// re-stamp manifest.yaml on every round of the wait until the whole
	// reload lands.
	if !bumpFileUntilReload(t, filepath.Join(dir, "manifest.yaml"),
		[]byte(hotReloadManifest("t.hr.watchman", "v2")), func() bool {
			m.mu.RLock()
			defer m.mu.RUnlock()
			p, ok := m.plugins["t.hr.watchman"]
			return ok && p != p1 && p.Manifest.Version == "v2"
		}, 6*time.Second) {
		t.Fatal("watchHotReload did not reload the whole plugin after a manifest.yaml change")
	}
}

// The watcher ignores everything that is not a plugin module: a notes file
// and a dot-file must not trigger a reload (a successful pool reload would
// drop the plugin's indexes — an index that survives proves none ran), and
// the watcher keeps reacting to real .lua edits afterwards.
func TestWatchHotReload_IgnoresNonLuaFiles(t *testing.T) {
	dir := writeTestPlugin(t, hotReloadManifest("t.hr.ignore", "v1"), hrInitV1)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	p := hotReloadPlugin(t, m, "t.hr.ignore")
	if err := pluginIndexes.put(p.Manifest.ID, "idx", &luaIndex{}); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not lua"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden.lua"), []byte("-- must not be watched"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Well past hotReloadDebounce: any misfired reload already ran.
	time.Sleep(time.Second)

	if pluginIndexes.get(p.Manifest.ID, "idx") == nil {
		t.Fatal("a notes.txt/.hidden.lua write must not trigger a pool reload")
	}

	// The watcher is still alive: a real .lua change reloads.
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(hrInitV2), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitForHotReload("real .lua change picked up", 6*time.Second, func() bool {
		return hotReloadGlobal(p, "marker") == "v2"
	}) {
		t.Fatal("watchHotReload stopped reacting to .lua changes")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// watchHotReloadPolling — the mtime fallback watcher
// ─────────────────────────────────────────────────────────────────────────────

// The polling watcher applies the same two outcomes by mtime alone: a .lua
// change reloads the pool and the watcher keeps running; a manifest.yaml
// change reloads the whole plugin and the watcher returns (its replacement
// takes over). Its tick is 2s, so this test inherently waits on that pace —
// bounded by generous deadlines, no fixed sleeps standing in for events.
func TestWatchHotReloadPolling_ReloadsLuaThenManifestChanges(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"),
		[]byte(hotReloadManifest("t.hr.poll", "v1")), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(script, []byte(hrInitV1), 0o644); err != nil {
		t.Fatal(err)
	}
	pool, err := NewLuaPool(1, script, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := &LuaPlugin{
		Manifest: LuaManifest{ID: "t.hr.poll"},
		Dir:      dir,
		Pool:     pool,
		stopHR:   make(chan struct{}),
	}
	m := newTestManager(t)

	done := make(chan struct{})
	go func() { defer close(done); m.watchHotReloadPolling(p) }()
	// Let the watcher take its initial stamps before anything changes.
	time.Sleep(200 * time.Millisecond)

	// Phase 1: a .lua change reloads the pool; the watcher keeps watching.
	if err := os.WriteFile(script, []byte(hrInitV2), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitForHotReload("polling picked up the .lua change", 6*time.Second, func() bool {
		return hotReloadGlobal(p, "marker") == "v2"
	}) {
		t.Fatal("watchHotReloadPolling did not reload the pool")
	}
	select {
	case <-done:
		t.Fatal("watchHotReloadPolling returned after a pool-only reload; it must keep watching")
	default:
	}

	// Phase 2: a manifest.yaml change reloads the whole plugin and ends the loop.
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"),
		[]byte(hotReloadManifest("t.hr.poll", "v2")), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitForHotReload("polling picked up the manifest change", 6*time.Second, func() bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		loaded, ok := m.plugins["t.hr.poll"]
		return ok && loaded.Manifest.Version == "v2"
	}) {
		t.Fatal("watchHotReloadPolling did not reload the whole plugin")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watchHotReloadPolling must return after a whole reload")
	}
}
