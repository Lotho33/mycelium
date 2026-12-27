package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"mycelium/internal/managers"
)

// callFactoryReset sends one POST /admin/factory-reset with a valid session
// cookie and the given password, through the same auth middleware the route
// uses.
func callFactoryReset(t *testing.T, password string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/factory-reset", bytes.NewReader([]byte(`{"password":"`+password+`"}`)))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	adminAuthMiddleware(factoryResetHandler)(rec, req)
	return rec
}

// failMyListDelete seeds one my_list row and installs a trigger that makes
// `DELETE FROM my_list` fail — the SQLITE_BUSY case the audit reports: a
// concurrent ImportTables (internal/managers/db_backup.go) holds the write
// lock past busy_timeout. my_list is one of the tables whose DELETE error was
// only logged, so the wipe used to go on and answer success.
func failMyListDelete(t *testing.T) {
	t.Helper()
	if _, err := managers.DB.Exec(`INSERT INTO my_list(owner_id, plugin_id, media_id, added_at) VALUES('p1','x','m',1)`); err != nil {
		t.Fatalf("seed my_list: %v", err)
	}
	if _, err := managers.DB.Exec(`CREATE TRIGGER my_list_busy BEFORE DELETE ON my_list BEGIN SELECT RAISE(ABORT, 'database is locked'); END`); err != nil {
		t.Fatalf("install my_list trigger: %v", err)
	}
}

// countRows returns how many rows table holds right now.
func countRows(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := managers.DB.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// A DELETE that fails must fail the whole reset: no table left half-empty and
// no "ok" answer. Every DELETE shares one transaction, so the ones that already
// ran are rolled back too, and nothing after them (files, Redis, settings)
// is touched.
func TestFactoryReset_FailedMyListDeleteRollsBackTheWholeReset(t *testing.T) {
	setupFactoryResetTestDB(t)
	withTestBasePath(t)
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	seedAdminPassword(t, "correct-horse-battery")
	failMyListDelete(t)

	rec := callFactoryReset(t, "correct-horse-battery")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body=%s; want 500 — a DELETE that failed must not report success", rec.Code, rec.Body.String())
	}

	for _, table := range []string{"pileus_profiles", "pileus_devices", "watch_history", "my_list"} {
		if n := countRows(t, table); n != 1 {
			t.Errorf("%s: %d rows after the failed reset; want 1 (the whole wipe must roll back)", table, n)
		}
	}

	if !managers.Settings.IsSetupDone() {
		t.Error("setup was cleared: the reset went on past the failed DELETE")
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminSessionCookie && c.MaxAge < 0 {
			t.Error("session cookie cleared: the reset went on past the failed DELETE")
		}
	}
}

// Same guarantee for the profiles-only wipe.
func TestWipeProfiles_FailedMyListDeleteRollsBackTheWholeWipe(t *testing.T) {
	setupFactoryResetTestDB(t)
	withTestBasePath(t)
	freshWipeLimiter(t)
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	seedAdminPassword(t, "correct-horse-battery")
	failMyListDelete(t)

	rec := callWipeProfiles(t, createAdminSession(), "correct-horse-battery", "203.0.113.40:1")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body=%s; want 500 — a DELETE that failed must not report success", rec.Code, rec.Body.String())
	}

	for _, table := range []string{"pileus_profiles", "watch_history", "my_list"} {
		if n := countRows(t, table); n != 1 {
			t.Errorf("%s: %d rows after the failed wipe; want 1 (the whole wipe must roll back)", table, n)
		}
	}
	// Paired devices survive the profiles wipe by design.
	if n := countRows(t, "pileus_devices"); n != 1 {
		t.Errorf("pileus_devices: %d rows; want 1", n)
	}
}
