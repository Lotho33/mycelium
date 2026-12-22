package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/managers"
)

// A non-dashboard API client (script, curl, automation) may send JSON numbers
// or booleans instead of strings. Every settings reader only understands
// strings — GetString returns the default for anything else, and Settings.port
// and settingNumber go through it — so a value stored as float64/bool gets a
// 200 and a silent no-op, permanently: Load() reparses config.json as float64
// too. saveSettings must normalize those scalars before saving.
func TestSaveSettings_NumberAndBoolValuesAreReadable(t *testing.T) {
	dir := sysSettingsReset(t)
	t.Setenv("SERVER_PORT", "")
	t.Setenv("DOWNLOAD_QUOTA_GB", "")

	rec := httptest.NewRecorder()
	saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"server_port":9000,"download_quota_gb":50,"warm_resolve_enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s; want 200", rec.Code, rec.Body.String())
	}

	if got := managers.Settings.ServerPort(); got != "9000" {
		t.Errorf(`Settings.ServerPort() = %q after {"server_port":9000}; want "9000" (still on the default %q)`,
			got, managers.DefaultServerPort)
	}
	if got := settingNumber("download_quota_gb", 20); got != 50 {
		t.Errorf(`settingNumber("download_quota_gb", 20) = %v after {"download_quota_gb":50}; want 50`, got)
	}
	if managers.Settings.GetBool("warm_resolve_enabled", true) {
		t.Error(`GetBool("warm_resolve_enabled", true) = true after {"warm_resolve_enabled":false}; want false`)
	}

	// It must survive a restart as well: config.json has to hold a string.
	managers.Settings.Load()
	if got := managers.Settings.ServerPort(); got != "9000" {
		t.Errorf(`after Load() Settings.ServerPort() = %q; want "9000"`, got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "data", "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("decode config.json: %v", err)
	}
	if _, ok := onDisk["server_port"].(string); !ok {
		t.Errorf("config.json holds server_port as %T, not a string: %s", onDisk["server_port"], raw)
	}
}
