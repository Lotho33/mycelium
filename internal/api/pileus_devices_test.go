package api

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// testDeviceSchema is a minimal stand-in for the pileus_devices table
// InitDB creates in production (internal/managers/database.go) — just the
// columns renameDevice / RevokeDevice / UnrevokeDevice / DeleteDevice touch,
// same shape as the pileus package's own testDeviceSchema.
const testDeviceSchema = `
CREATE TABLE pileus_devices (
	device_id    TEXT PRIMARY KEY,
	created_at   TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	last_seen_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	label        TEXT NOT NULL DEFAULT '',
	revoked_at   TIMESTAMP,
	token_gen    TEXT NOT NULL DEFAULT ''
);`

func setupDeviceAPITestDB(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(testDeviceSchema +
		"CREATE TABLE watch_history (client_id TEXT, provider_id TEXT, playable_id TEXT);" +
		managers.MyListSchema + managers.PlaylistsSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() {
		db.Close()
		managers.DB = prev
	})
}

// deviceRequest goes through the real mux (RegisterPileusDeviceRoutes) so
// {id} path values are populated, behind a valid admin session — same auth
// boundary as production.
func deviceRequest(t *testing.T, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })

	var reqBody *bytes.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	} else {
		reqBody = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reqBody)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})

	mux := http.NewServeMux()
	RegisterPileusDeviceRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// rename/revoke/unrevoke/delete on a device_id that was never paired must be
// 404, not 200: the UPDATE/DELETE touches no row, and reporting success
// hides a typo'd id from the dashboard.
func TestPileusDeviceOps_MissingDeviceIs404(t *testing.T) {
	setupDeviceAPITestDB(t)

	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{"rename", http.MethodPost, "/admin/pileus/devices/ghost/rename", []byte(`{"label":"TV salotto"}`)},
		{"revoke", http.MethodPost, "/admin/pileus/devices/ghost/revoke", nil},
		{"unrevoke", http.MethodPost, "/admin/pileus/devices/ghost/unrevoke", nil},
		{"delete", http.MethodDelete, "/admin/pileus/devices/ghost", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := deviceRequest(t, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// Revoking an already-revoked device is idempotent: 200 both times, since
// the device exists and RevokeDevice keeps its original no-RowsAffected shape.
func TestPileusDeviceOps_DoubleRevokeIs200(t *testing.T) {
	setupDeviceAPITestDB(t)
	if _, err := managers.DB.Exec(`INSERT INTO pileus_devices (device_id) VALUES ('tv-salotto')`); err != nil {
		t.Fatalf("insert device: %v", err)
	}
	for i := 0; i < 2; i++ {
		rec := deviceRequest(t, http.MethodPost, "/admin/pileus/devices/tv-salotto/revoke", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("revoke #%d: expected 200, got %d: %s", i+1, rec.Code, rec.Body.String())
		}
	}
}

// The happy path must keep working: every op on a paired device is 200.
func TestPileusDeviceOps_ExistingDeviceOK(t *testing.T) {
	setupDeviceAPITestDB(t)
	if _, err := managers.DB.Exec(`INSERT INTO pileus_devices (device_id) VALUES ('tv-salotto')`); err != nil {
		t.Fatalf("insert device: %v", err)
	}

	ops := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{"rename", http.MethodPost, "/admin/pileus/devices/tv-salotto/rename", []byte(`{"label":"TV salotto"}`)},
		{"revoke", http.MethodPost, "/admin/pileus/devices/tv-salotto/revoke", nil},
		{"unrevoke", http.MethodPost, "/admin/pileus/devices/tv-salotto/unrevoke", nil},
		{"delete", http.MethodDelete, "/admin/pileus/devices/tv-salotto", nil},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			rec := deviceRequest(t, op.method, op.path, op.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}
