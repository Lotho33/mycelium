package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/engine"
)

// restartPluginRequest drives POST /admin/lua-plugins/state/{plugin_id}.
func restartPluginRequest(t *testing.T, pluginID, action string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/lua-plugins/state/"+pluginID,
		strings.NewReader(`{"action":"`+action+`"}`))
	req.SetPathValue("plugin_id", pluginID)
	rec := httptest.NewRecorder()
	setLuaPluginState(rec, req)
	return rec
}

// A restart whose reload fails must not deregister the plugin: plugins/<id> is
// still intact on disk, so the dashboard must be able to bring it back once
// the broken edit is fixed. Unloading first leaves an intact plugin out of the
// registry, and the handler's Has(pluginID) guard then answers 404 to every
// later start/stop/restart.
func TestRestartFailedReloadKeepsPluginRecoverable(t *testing.T) {
	tmp := t.TempDir()
	oldBase := core.BasePath
	core.BasePath = tmp
	t.Cleanup(func() { core.BasePath = oldBase })

	const id = "auditrestart"
	dir := core.AppPath("plugins", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("manifest.yaml", manifest)
	write("init.lua", "function probe() return {v=1} end")

	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("initial LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })

	// The admin saves a broken init.lua from the editor and presses "Riavvia".
	write("init.lua", "this is not lua (")
	if rec := restartPluginRequest(t, id, "restart"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("restart with a broken init.lua: status = %d, body=%s; want 500", rec.Code, rec.Body.String())
	}
	if !engine.LuaPlugins.Has(id) {
		t.Fatal("evidence: the reload failed and the plugin is no longer registered " +
			"(plugins/" + id + " is intact, but every later start/stop/restart answers 404)")
	}

	// Fixing the file must be enough to bring the plugin back from the dashboard.
	write("init.lua", "function probe() return {v=2} end")
	if rec := restartPluginRequest(t, id, "restart"); rec.Code != http.StatusOK {
		t.Fatalf("restart after fixing init.lua: status = %d, body=%s; want 200 "+
			"(the plugin, plugins/"+id+" intact, can never be brought back from the dashboard)",
			rec.Code, rec.Body.String())
	}
	if !engine.LuaPlugins.Has(id) {
		t.Fatal("plugin not registered after the successful restart")
	}
}
