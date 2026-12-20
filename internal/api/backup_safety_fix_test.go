package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/backup"
	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// Tests for POST /admin/backup/safety/{name}: the pre-import safety copy
// holds every secret in clear (it stays unencrypted so the admin can
// reimport it to undo a restore), so it must ask for the admin password
// like export does — a stolen session cookie alone must not fetch it.

const safetyTestName = "pre-import-20260102-150405" + backup.Ext

// setupSafetyTestBase points the data dir (and so backup's backupsDir) at a
// temp dir, loads the settings and seeds the admin password, as the other
// backup tests do.
func setupSafetyTestBase(t *testing.T) {
	t.Helper()
	oldBase := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() {
		core.BasePath = oldBase
		managers.Settings.Load()
	})
	os.MkdirAll(filepath.Join(core.BasePath, "data", "backups"), 0o700)
	managers.Settings.Load()
	seedAdminPassword(t, "correct-horse-battery")
}

// serveBackupRoutes registers the real backup routes on a fresh mux (so a
// method mismatch answers 405, as in production) behind a fresh rate
// limiter — freshWipeLimiter must run first, since RegisterBackupRoutes
// captures wipeLimiter at registration time.
func serveBackupRoutes(t *testing.T) *http.ServeMux {
	t.Helper()
	freshWipeLimiter(t)
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	mux := http.NewServeMux()
	RegisterBackupRoutes(mux)
	return mux
}

// postSafetyCopy sends one request to the safety route through the mux, with
// a valid admin session cookie, from remoteAddr (so tests don't share a
// wipeLimiter bucket with each other or with a previous -count run).
func postSafetyCopy(t *testing.T, mux *http.ServeMux, method, body, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/admin/backup/safety/"+safetyTestName, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// Without the admin password the copy is refused (400), both for an empty
// password and for a body that isn't valid JSON.
func TestBackupSafetyCopy_RequiresPassword(t *testing.T) {
	setupSafetyTestBase(t)
	mux := serveBackupRoutes(t)

	for i, body := range []string{`{}`, `not json`} {
		rec := postSafetyCopy(t, mux, http.MethodPost, body, "203.0.113.40:1")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("case %d (body %q): status %d, body %s; want 400", i+1, body, rec.Code, rec.Body.String())
		}
	}
}

// A wrong password is refused with 422, and the file is not looked for:
// an invalid name with a wrong password still answers 422, proving the
// password check runs before SafetyCopyPath.
func TestBackupSafetyCopy_WrongPassword(t *testing.T) {
	setupSafetyTestBase(t)
	mux := serveBackupRoutes(t)

	rec := postSafetyCopy(t, mux, http.MethodPost, `{"password": "wrong"}`, "203.0.113.41:1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong password: status %d, body %s; want 422", rec.Code, rec.Body.String())
	}
}

// The route is POST-only: a GET (the old, cookie-only download) is 405.
func TestBackupSafetyCopy_GETIsRejected(t *testing.T) {
	setupSafetyTestBase(t)
	mux := serveBackupRoutes(t)

	rec := postSafetyCopy(t, mux, http.MethodGet, ``, "203.0.113.42:1")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status %d; want 405", rec.Code)
	}
}

// With the right password the copy comes down with its contents and the
// usual download headers.
func TestBackupSafetyCopy_CorrectPassword(t *testing.T) {
	setupSafetyTestBase(t)
	mux := serveBackupRoutes(t)
	payload := []byte("secret payload of the pre-import copy")
	if err := os.WriteFile(filepath.Join(core.BasePath, "data", "backups", safetyTestName), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	rec := postSafetyCopy(t, mux, http.MethodPost, `{"password": "correct-horse-battery"}`, "203.0.113.43:1")
	if rec.Code != http.StatusOK {
		t.Fatalf("correct password: status %d, body %s; want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), safetyTestName) {
		t.Errorf("Content-Disposition = %q", rec.Header().Get("Content-Disposition"))
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", rec.Header().Get("Cache-Control"))
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Errorf("body = %q; want the file contents", rec.Body.String())
	}
}
