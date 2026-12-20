package backup

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
)

// A staged database that can't be read (truncated file, changed format,
// hand-built archive) must not be accepted as a backup holding nothing:
// sql.Open doesn't fail, every query against the file does, and describe()
// used to discard all those failures, so Stage() succeeded with no warnings
// and no profiles/devices sections — a broken backup that looked empty.
func TestStageUnreadableStagedDBWarns(t *testing.T) {
	oldBase := core.BasePath
	t.Cleanup(func() { core.BasePath = oldBase })
	core.BasePath = t.TempDir()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	man, _ := json.Marshal(Manifest{Format: formatName, FormatVersion: formatVersion})
	addBytes(zw, entryManifest, man)
	addBytes(zw, entryConfig, []byte(`{"master_admin_hash":"hash"}`))
	addBytes(zw, entryDB, []byte("not a SQLite database, just bytes"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	sum, err := Stage(&buf, "")
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	// What the archive's files do describe is still reported.
	if findSection(sum, SecIdentity) == nil {
		t.Errorf("identity section missing: sections=%d", len(sum.Sections))
	}
	// The unreadable database is reported, not passed as an empty one.
	var warned bool
	for _, w := range sum.Warnings {
		if strings.Contains(w, "database") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("unreadable staged database passed without a warning: warnings=%v sections=%d", sum.Warnings, len(sum.Sections))
	}
}

// A readable database from an older version, lacking tables and columns added
// since (no my_list, plugin_secrets or pileus_profiles; pileus_devices without
// revoked_at), is not an unreadable one: no warning, and its devices are
// still counted.
func TestStageOlderStagedDBDoesNotWarn(t *testing.T) {
	oldBase := core.BasePath
	t.Cleanup(func() { core.BasePath = oldBase })
	core.BasePath = t.TempDir()

	dbPath := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE pileus_devices (device_id TEXT PRIMARY KEY, label TEXT)`,
		`INSERT INTO pileus_devices VALUES ('d1', 'TV')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	man, _ := json.Marshal(Manifest{Format: formatName, FormatVersion: formatVersion})
	addBytes(zw, entryManifest, man)
	addBytes(zw, entryConfig, []byte(`{"master_admin_hash":"hash"}`))
	addBytes(zw, entryDB, raw)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	sum, err := Stage(&buf, "")
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	for _, w := range sum.Warnings {
		if strings.Contains(w, "database") {
			t.Errorf("older but readable database reported as unreadable: %q", w)
		}
	}
	devs := findSection(sum, SecDevices)
	if devs == nil || len(devs.Items) != 1 || devs.Items[0].Count != 1 {
		t.Errorf("devices of the older backup not counted: %+v", devs)
	}
}
