package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"mycelium/internal/managers"
	"mycelium/internal/pileus"
)

// pairingCodePattern is what pileus.GeneratePairingCode can produce: 6
// characters from the typeable alphabet (no 0/O, 1/I/L).
var pairingCodePattern = regexp.MustCompile(`^[2-9A-HJ-KMNP-Z]{6}$`)

func pairingTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	RegisterPairingRoutes(mux)
	return mux
}

// pairingAuthedRequest carries a freshly minted, valid admin session cookie
// through the real adminAuthMiddleware chain. The signing key is a package
// global: save the value in force and restore exactly that afterwards, not
// nil, so tests running after this one see the state they would have seen
// without it.
func pairingAuthedRequest(t *testing.T, method, path string) *http.Request {
	t.Helper()
	prev := adminSessionKey
	SetAdminSessionKey([]byte("pairing-test-key"))
	t.Cleanup(func() { adminSessionKey = prev })
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	return req
}

// isolatePairing neutralises the environment VerifyPairingCode reads from
// outside the code under test: MYCELIUM_STATIC_PAIRING_CODE (t.Setenv, so
// the outcome cannot depend on where the suite happens to run and the
// original value is restored afterwards) and the invite DB (the dashboard
// pairing path must be exercised in isolation).
func isolatePairing(t *testing.T) {
	t.Helper()
	t.Setenv("MYCELIUM_STATIC_PAIRING_CODE", "")
	prev := managers.DB
	managers.DB = nil
	t.Cleanup(func() { managers.DB = prev })
}

// clearPairing isolates the environment (isolatePairing) and resets the
// package-global pending code to "none". currentPairing is unexported and
// GeneratePairingCode can only replace it, so the wrong-guess backstop in
// VerifyPairingCode is the only public path that clears the state entirely:
// mint a fresh code (replacing any leftover, possibly used one) and burn it
// with guesses that can never match ("000000" contains no code-alphabet
// character). The loop bound deliberately encodes no knowledge of the
// internal cap and fails loudly if the state never clears. Leaves the state
// where it starts: nil.
func clearPairing(t *testing.T) {
	t.Helper()
	isolatePairing(t)
	pileus.GeneratePairingCode()
	for i := 0; i < 1000; i++ {
		if active, _, _, _ := pileus.PairingStatus(); !active {
			return
		}
		if pileus.VerifyPairingCode("000000", "burner") {
			t.Fatal("an unmatchable guess was accepted")
		}
	}
	t.Fatal("pending pairing code not cleared")
}

// mintPairingCode POSTs through the mux and returns the code and its expiry.
func mintPairingCode(t *testing.T, mux *http.ServeMux) (code string, expiresAt int64) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, pairingAuthedRequest(t, http.MethodPost, "/admin/pileus/pairing/token"))
	if rec.Code != http.StatusOK {
		t.Fatalf("mint: status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode mint response: %v", err)
	}
	code, _ = out["code"].(string)
	exp, _ := out["expires_at"].(float64)
	if code == "" || exp == 0 {
		t.Fatalf("mint response incomplete: %s", rec.Body.String())
	}
	return code, int64(exp)
}

func pairingStatusGET(t *testing.T, mux *http.ServeMux) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, pairingAuthedRequest(t, http.MethodGet, "/admin/pileus/pairing/token"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	return out
}

// POST mints a fresh 6-character code valid for 5 minutes, and nothing else.
func TestGeneratePairingToken_MintsCode(t *testing.T) {
	clearPairing(t)
	mux := pairingTestMux()
	before := time.Now().Unix()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, pairingAuthedRequest(t, http.MethodPost, "/admin/pileus/pairing/token"))
	after := time.Now().Unix()

	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status = %d, content-type = %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("response keys = %v, want exactly code + expires_at", out)
	}
	code, _ := out["code"].(string)
	if !pairingCodePattern.MatchString(code) {
		t.Fatalf("code %q is not a typeable 6-character code", code)
	}
	// The exact TTL window is asserted in internal/pileus (pairing_expiry_test.go),
	// where the unexported pairingTTL is reachable; hard-coding it here would
	// only duplicate a production constant. At this layer: a future expiry.
	exp, _ := out["expires_at"].(float64)
	if int64(exp) <= before {
		t.Fatalf("expires_at %d is not in the future (minted in [%d, %d])", int64(exp), before, after)
	}
}

// Only one code is pending at a time: minting replaces the previous one,
// which stops verifying (retry while the random codes could collide).
func TestGeneratePairingToken_ReplacesPendingCode(t *testing.T) {
	clearPairing(t)
	mux := pairingTestMux()

	first, _ := mintPairingCode(t, mux)
	second := first
	for i := 0; i < 10 && second == first; i++ {
		second, _ = mintPairingCode(t, mux)
	}
	if second == first {
		t.Fatal("two mints produced the same code")
	}
	if pileus.VerifyPairingCode(first, "replaced-device") {
		t.Fatal("the replaced code still verifies")
	}
	if !pileus.VerifyPairingCode(second, "current-device") {
		t.Fatal("the current code did not verify")
	}
}

// Once a device presents the code it is consumed: the status reports the
// device, and the code can never be reused.
func TestPairingTokenStatus_UsedDevice(t *testing.T) {
	clearPairing(t)
	mux := pairingTestMux()
	code, _ := mintPairingCode(t, mux)

	if !pileus.VerifyPairingCode(code, "living-room-tv") {
		t.Fatal("the minted code did not verify")
	}
	out := pairingStatusGET(t, mux)
	if out["active"] != true || out["used"] != true || out["device_id"] != "living-room-tv" {
		t.Fatalf("status = %v", out)
	}
	if _, ok := out["expires_at"]; !ok {
		t.Fatalf("expires_at missing for a used code: %v", out)
	}
	if pileus.VerifyPairingCode(code, "second-device") {
		t.Fatal("a used code verified again")
	}
}

// Wrong guesses are bounded: after the attempt cap the code is gone and the
// dashboard sees no active pairing.
func TestPairingTokenStatus_BurnedByWrongGuesses(t *testing.T) {
	clearPairing(t)
	mux := pairingTestMux()
	mintPairingCode(t, mux)

	for i := 0; i < 80; i++ {
		if active, _, _, _ := pileus.PairingStatus(); !active {
			break
		}
		if pileus.VerifyPairingCode("000000", "guess") {
			t.Fatal("wrong guess accepted")
		}
	}
	if active, _, _, _ := pileus.PairingStatus(); active {
		t.Fatal("code survived 80 wrong guesses")
	}

	out := pairingStatusGET(t, mux)
	if out["active"] != false || out["used"] != false {
		t.Fatalf("status = %v", out)
	}
	if _, ok := out["expires_at"]; ok {
		t.Fatalf("expires_at present with no active code: %v", out)
	}
	if _, ok := out["device_id"]; ok {
		t.Fatalf("device_id present with no active code: %v", out)
	}
}

// With nothing pending the poller gets a flat "no": no expiry, no device.
func TestPairingTokenStatus_NoPendingCode(t *testing.T) {
	clearPairing(t)
	out := pairingStatusGET(t, pairingTestMux())
	if len(out) != 2 || out["active"] != false || out["used"] != false {
		t.Fatalf("status = %v, want exactly active + used, both false", out)
	}
}

// The endpoints sit behind the admin session: no cookie means 401 JSON for
// API clients, a login redirect for browsers, and a garbage cookie is
// refused like any unauthenticated request.
func TestPairingRoutes_RequireAdminSession(t *testing.T) {
	mux := pairingTestMux()

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/admin/pileus/pairing/token", nil)
	r.Header.Set("Accept", "application/json")
	mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "non autorizzato") {
		t.Fatalf("no cookie (json accept): %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/admin/pileus/pairing/token", nil)
	r.Header.Set("Accept", "text/html")
	mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("no cookie (browser): %d %q", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodPost, "/admin/pileus/pairing/token", nil)
	r.Header.Set("Accept", "application/json")
	r.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "garbage"})
	mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("garbage cookie: %d", rec.Code)
	}
}

// A session signed under another key, or past its expiry, is refused the
// same way as no session at all.
func TestPairingRoutes_ExpiredAndForeignKeysRejected(t *testing.T) {
	mux := pairingTestMux()
	prev := adminSessionKey
	t.Cleanup(func() { adminSessionKey = prev })
	SetAdminSessionKey([]byte("pairing-test-key"))

	// Correctly signed, but past its expiry.
	id, exp := "expired-id", time.Now().Add(-time.Hour).Unix()
	expired := fmt.Sprintf("%s.%d.%s", id, exp, signAdminSession(id, exp))

	// Minted under a different key: the signature no longer verifies.
	SetAdminSessionKey([]byte("pairing-test-key-2"))
	foreign := createAdminSession()
	SetAdminSessionKey([]byte("pairing-test-key"))

	for _, token := range []string{expired, foreign} {
		req := httptest.NewRequest(http.MethodGet, "/admin/pileus/pairing/token", nil)
		req.Header.Set("Accept", "application/json")
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: token})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("session %q: status = %d, want 401", token, rec.Code)
		}
	}
}

// Only POST and GET on the token path are wired; everything else is a mux
// rejection, before any auth runs.
func TestPairingRoutes_WrongMethodAndPath(t *testing.T) {
	mux := pairingTestMux()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/admin/pileus/pairing/token", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE on the token path: %d, want 405", rec.Code)
	}

	for _, path := range []string{"/admin/pileus/pairing", "/admin/pileus/pairing/status"} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d, want 404", path, rec.Code)
		}
	}
}
