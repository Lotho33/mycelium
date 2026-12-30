package backup

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

func pluginSourcesJSON(ids ...string) string {
	m := map[string]any{}
	for _, id := range ids {
		m[id] = map[string]any{"source": "o/r", "auto_update": true, "version": "v1"}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func installedPluginDir(t *testing.T, id string) {
	write(t, core.AppPath("plugins", id, "manifest.yaml"), "id: "+id+"\nname: "+id+"\nversion: 1.0.0\n")
	write(t, core.AppPath("plugins", id, "init.lua"), "return {}\n")
}

// TestAuditRestorePluginSourcesFollowsPluginSelection: plugin_sources is one
// JSON map plugin id → source, so classifyKey files it under settings.
// Restoring that section must not carry the sources of the plugins the admin
// left out of the plugins section — runAutoUpdates would find the entry, see
// that the plugin is not loaded and download, install and load it anyway. The
// sources are taken entry by entry, for the plugins being imported, and the
// ones this server already has are kept.
func TestAuditRestorePluginSourcesFollowsPluginSelection(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() {
		core.BasePath, managers.DB = oldBase, oldDB
		managers.Settings.Load()
	})

	// ── Server of origin: two plugins installed from a source ──
	newServer(t, map[string]any{"plugin_sources": pluginSourcesJSON("kept", "dropped")})
	installedPluginDir(t, "kept")
	installedPluginDir(t, "dropped")

	var file bytes.Buffer
	if err := Export(&file, ""); err != nil {
		t.Fatalf("Export: %v", err)
	}
	exported := file.Bytes()

	// ── This server: a plugin of its own, no source for the others ──
	newServer(t, map[string]any{"plugin_sources": pluginSourcesJSON("mine")})

	// The admin restores the settings and the plugin "kept" only: "dropped" is
	// deliberately left out of the plugins section.
	if _, err := Stage(bytes.NewReader(exported), ""); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := Schedule(Selection{SecSettings: {"plugin_sources"}, SecPlugins: {"kept"}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()

	got := managers.Settings.GetString("plugin_sources", "")
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("plugin_sources after the restore is not a JSON object (%q): %v", got, err)
	}
	if _, ok := m["dropped"]; ok {
		t.Errorf("the source of the plugin the admin left out was imported: %s", got)
	}
	if _, ok := m["kept"]; !ok {
		t.Errorf("the source of the imported plugin is missing: %s", got)
	}
	if _, ok := m["mine"]; !ok {
		t.Errorf("this server's own source was overwritten: %s", got)
	}
	if _, err := os.Stat(core.AppPath("plugins", "dropped")); err == nil {
		t.Error("plugins/dropped was restored although it was not chosen")
	}

	// Restoring the settings alone must not wipe the sources this server has.
	newServer(t, map[string]any{"plugin_sources": pluginSourcesJSON("mine")})
	if _, err := Stage(bytes.NewReader(exported), ""); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := Schedule(Selection{SecSettings: {"plugin_sources"}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()
	if got := managers.Settings.GetString("plugin_sources", ""); got != pluginSourcesJSON("mine") {
		t.Errorf("plugin_sources after a settings-only restore = %s, want %s", got, pluginSourcesJSON("mine"))
	}
}
