package backup

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// TestRestoreOldBackupWithoutProfilesImportsWhatWasChosen: a backup made by a
// version that already had plugin_secrets and pileus_devices but not yet
// pileus_profiles. Stage() accepts it (describe ignores "no such table") and
// the summary offers the plugins and the devices, so the admin chooses both.
// The plugin_secrets copy must not name bk.pileus_profiles when the backup has
// no such table: ImportTables runs every copy in one transaction, so that one
// failing statement would roll back the devices, the history and the list the
// admin chose too.
func TestRestoreOldBackupWithoutProfilesImportsWhatWasChosen(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() {
		core.BasePath, managers.DB = oldBase, oldDB
		managers.Settings.Load()
	})

	newServer(t, map[string]any{"pileus_jwt_secret": "jwt"})

	// The old server's database: no pileus_profiles, no pileus_profile_trust.
	oldPath := filepath.Join(t.TempDir(), "mycelium.db")
	odb, err := sql.Open("sqlite", "file:"+oldPath)
	if err != nil {
		t.Fatalf("open the old database: %v", err)
	}
	if _, err := odb.Exec(`
		CREATE TABLE watch_history (
			client_id TEXT, provider_id TEXT, playable_id TEXT, title TEXT,
			PRIMARY KEY (client_id, provider_id, playable_id)
		);
		CREATE TABLE pileus_devices (device_id TEXT PRIMARY KEY);
		CREATE TABLE my_list (
			owner_id TEXT NOT NULL, plugin_id TEXT NOT NULL, media_id TEXT NOT NULL,
			added_at INTEGER NOT NULL,
			PRIMARY KEY (owner_id, plugin_id, media_id)
		);
		CREATE TABLE plugin_secrets (
			plugin_id TEXT NOT NULL, profile_id TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL,
			PRIMARY KEY (plugin_id, profile_id, key)
		);
		INSERT INTO pileus_devices(device_id) VALUES('d1');
		INSERT INTO watch_history(client_id, provider_id, playable_id, title) VALUES('d1','demo','m1','Film');
		INSERT INTO my_list(owner_id, plugin_id, media_id, added_at) VALUES('d1','demo','m1',1);
		INSERT INTO plugin_secrets(plugin_id, profile_id, key, value) VALUES('demo','','login','globale');
	`); err != nil {
		t.Fatalf("old schema: %v", err)
	}
	if err := odb.Close(); err != nil {
		t.Fatalf("close the old database: %v", err)
	}

	var file bytes.Buffer
	zw := zip.NewWriter(&file)
	man, _ := json.Marshal(Manifest{Format: formatName, FormatVersion: formatVersion, CoreVersion: "2.0.0", CreatedAt: 1700000000, Hostname: "vecchio"})
	if err := addBytes(zw, entryManifest, man); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if err := addBytes(zw, entryConfig, []byte(`{"lua:demo:global:token":"abc"}`)); err != nil {
		t.Fatalf("config: %v", err)
	}
	raw, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatalf("read the old database: %v", err)
	}
	if err := addBytes(zw, entryDB, raw); err != nil {
		t.Fatalf("database: %v", err)
	}
	if err := addBytes(zw, dirPlugins+"demo/manifest.yaml", []byte("id: demo\nname: Demo\nversion: 1.2.0\n")); err != nil {
		t.Fatalf("plugin manifest: %v", err)
	}
	if err := addBytes(zw, dirPlugins+"demo/init.lua", []byte("return {}\n")); err != nil {
		t.Fatalf("plugin file: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("archive: %v", err)
	}

	// The admin is offered the plugin and the devices, and picks them.
	sum, err := Stage(bytes.NewReader(file.Bytes()), "")
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if findSection(sum, SecPlugins) == nil || findSection(sum, SecDevices) == nil {
		t.Fatalf("sections = %+v", sum.Sections)
	}
	if _, err := Schedule(Selection{SecPlugins: {"demo"}, SecDevices: {itemAll}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()

	st := CurrentStatus()
	if st.Last == nil {
		t.Fatal("no import result")
	}
	if len(st.Last.Errors) != 0 {
		t.Fatalf("import errors = %v (rows = %v)", st.Last.Errors, st.Last.Rows)
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM pileus_devices WHERE device_id='d1'`:                     1,
		`SELECT COUNT(*) FROM watch_history WHERE client_id='d1'`:                      1,
		`SELECT COUNT(*) FROM my_list WHERE owner_id='d1'`:                             1,
		`SELECT COUNT(*) FROM plugin_secrets WHERE plugin_id='demo' AND profile_id=''`: 1,
	} {
		if n := countRows(t, q); n != want {
			t.Errorf("%s = %d, want %d (the missing bk.pileus_profiles rolled the whole import back)", q, n, want)
		}
	}
}
