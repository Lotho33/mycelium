package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"mycelium/internal/backup"
	"mycelium/internal/managers"
)

// Regression: factoryResetHandler claimed to delete everything, but data/backups
// was never touched — the exports the admin downloaded and the pre-import safety
// copies (backup.Schedule writes them unencrypted, so they can be reimported)
// survived, keeping the admin hash, the JWT secret and the plugin secrets on
// disk after a reset.
func TestFactoryReset_WipesBackupFiles(t *testing.T) {
	setupFactoryResetTestDB(t)
	base := withTestBasePath(t)
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	seedAdminPassword(t, "correct-horse-battery")

	backups := filepath.Join(base, "data", "backups")
	staged := filepath.Join(backups, "staged")
	if err := os.MkdirAll(staged, 0o700); err != nil {
		t.Fatalf("mkdir backups: %v", err)
	}
	seeded := []string{
		filepath.Join(backups, "pre-import-20260102-150405"+backup.Ext),
		filepath.Join(backups, "mycelium-server-20260102-1500"+backup.Ext),
		filepath.Join(staged, "mycelium.db"),
		filepath.Join(staged, "pending.json"),
	}
	for _, p := range seeded {
		if err := os.WriteFile(p, []byte("secret payload"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", p, err)
		}
	}

	if !managers.Settings.IsSetupDone() {
		t.Fatal("precondition failed: setup should look done before the reset")
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/factory-reset", bytes.NewReader([]byte(`{"password":"correct-horse-battery"}`)))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	adminAuthMiddleware(factoryResetHandler)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, p := range seeded {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived the factory reset (stat err=%v)", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(backups); !os.IsNotExist(err) {
		t.Errorf("expected data/backups to be removed, stat err=%v", err)
	}

	// The response reports per-category counts, so the wiped backups must be
	// counted too — otherwise the wipe is invisible to the operator.
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	if n, _ := resp["backup_files"].(float64); n != float64(len(seeded)) {
		t.Errorf("backup_files = %v; want %d (%s)", resp["backup_files"], len(seeded), rec.Body.String())
	}
}
