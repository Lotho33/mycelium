package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mycelium/internal/engine"
)

// installPluginZip takes pluginUploadMu for its whole critical section
// (backup → unload → removeLuaFiles → mergeDirInto → LoadPlugin) and, on
// failure, renames the backup back into plugins/<id> and reloads it. Every
// other path that touches plugins/<id> must run under the same lock: an
// uninstall that RemoveAll's the directory mid-merge makes the merge fail, and
// restore() then renames the backup back and reloads the plugin *after* the
// uninstall reported success and forgot its source; a restart unloads/reloads
// the pool while a merge is writing the same .lua files.
//
// The interleaving cannot be forced from outside without a hook in production
// code, so these probes hold pluginUploadMu themselves — standing in for an
// install inside its critical section — and assert the handler waits instead of
// touching plugins/<id>.

const lockWaitProbe = 300 * time.Millisecond

// holdPluginUploadMu locks pluginUploadMu and returns the func that releases
// it. It is also released on cleanup, so a failed probe cannot wedge the rest
// of the package.
func holdPluginUploadMu(t *testing.T) func() {
	t.Helper()
	pluginUploadMu.Lock()
	var once sync.Once
	release := func() { once.Do(func() { pluginUploadMu.Unlock() }) }
	t.Cleanup(release)
	return release
}

// seedLuaPlugin installs a minimal loaded plugin under plugins/<id>.
func seedLuaPlugin(t *testing.T, id string) string {
	t.Helper()
	pluginsDir := withTempPluginsRoot(t)
	dir := filepath.Join(pluginsDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	for name, content := range map[string]string{
		"manifest.yaml": manifest,
		"init.lua":      "function probe() return {v=1} end",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
	return dir
}

func postUninstallLuaPlugin(id string) chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodDelete, "/admin/lua-plugins/uninstall",
			strings.NewReader(`{"plugin_id":"`+id+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		uninstallLuaPlugin(rec, req)
		done <- rec
	}()
	return done
}

func postLuaPluginState(pluginID, action string) chan *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/lua-plugins/state/{plugin_id}", setLuaPluginState)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/admin/lua-plugins/state/"+pluginID,
			strings.NewReader(`{"action":"`+action+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		done <- rec
	}()
	return done
}

func waitForHandlerDone(t *testing.T, done chan *httptest.ResponseRecorder, what string) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-done:
		return rec
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not answer within 10s", what)
		return nil
	}
}

// TestUninstallLuaPlugin_WaitsForInstallLock: uninstall must not RemoveAll
// plugins/<id> while an install is inside its critical section.
func TestUninstallLuaPlugin_WaitsForInstallLock(t *testing.T) {
	const id = "uninstalllock"
	dir := seedLuaPlugin(t, id)

	release := holdPluginUploadMu(t) // an install is in its critical section
	done := postUninstallLuaPlugin(id)

	select {
	case rec := <-done:
		release()
		t.Fatalf("uninstall ran while pluginUploadMu was held by an install (status %d, body %s): "+
			"it can RemoveAll plugins/%s in the middle of a merge", rec.Code, rec.Body.String(), id)
	case <-time.After(lockWaitProbe):
		// Still waiting: this is the wanted behaviour.
	}
	if _, err := os.Stat(filepath.Join(dir, "init.lua")); err != nil {
		t.Fatalf("plugins/%s was mutated behind the lock: %v", id, err)
	}

	release()
	rec := waitForHandlerDone(t, done, "uninstall")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("plugins/%s still exists after uninstall (stat err = %v)", id, err)
	}
	if engine.LuaPlugins.Has(id) {
		t.Errorf("plugin %q is still loaded after uninstall", id)
	}
}

// TestRestartLuaPlugin_WaitsForInstallLock: restart reloads manifest and
// scripts from disk, so it must not run beside an install writing those files.
func TestRestartLuaPlugin_WaitsForInstallLock(t *testing.T) {
	const id = "restartlock"
	dir := seedLuaPlugin(t, id)
	if !engine.LuaPlugins.IsOperational(id) {
		t.Fatal("plugin not operational: restart would be refused before reaching the lock")
	}

	release := holdPluginUploadMu(t) // an install is in its critical section
	done := postLuaPluginState(id, "restart")

	select {
	case rec := <-done:
		release()
		t.Fatalf("restart ran while pluginUploadMu was held by an install (status %d, body %s): "+
			"it unloads/reloads plugins/%s beside a merge in progress", rec.Code, rec.Body.String(), id)
	case <-time.After(lockWaitProbe):
		// Still waiting: this is the wanted behaviour.
	}

	release()
	rec := waitForHandlerDone(t, done, "restart")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if !engine.LuaPlugins.Has(id) {
		t.Errorf("plugin %q not reloaded by restart", id)
	}
	if _, err := os.Stat(filepath.Join(dir, "init.lua")); err != nil {
		t.Errorf("restart lost the plugin directory: %v", err)
	}
}
