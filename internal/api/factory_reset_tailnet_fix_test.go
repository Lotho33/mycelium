package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"mycelium/internal/managers"
	"mycelium/internal/pileus"
	"mycelium/internal/remote"
)

// A factory reset wipes master_admin_hash, which reopens POST /setup/save —
// and setupAllowedFrom counts 100.64.0.0/10 as local, so any tailnet peer,
// including one the node was shared with through /admin/remote (device
// invites), can claim the admin account. docs/remote-access.md accepts that
// only because remote access can be enabled after setup by an admin: a reset
// therefore has to take the node off the tailnet (Logout also wipes
// data/tailscale), and a pairing code minted before it must not survive it.
func TestFactoryReset_TakesNodeOffTailnetAndDropsPairingCode(t *testing.T) {
	setupFactoryResetTestDB(t)
	f := setupRemoteTest(t) // temp core.BasePath, settings reloaded from it
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	seedAdminPassword(t, "correct-horse-battery")

	if !setupAllowedFrom("100.64.0.99") {
		t.Fatal("precondition failed: this test assumes the tailnet range counts as local for /setup")
	}

	// An admin enabled remote access, so the node is up on the tailnet.
	f.mu.Lock()
	f.running = true
	f.status = remote.Status{State: remote.StateRunning, IPv4: "100.64.0.10"}
	f.mu.Unlock()

	code, _ := pileus.GeneratePairingCode()
	if active, _, _, _ := pileus.PairingStatus(); !active {
		t.Fatal("precondition failed: the pairing code should be pending")
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/factory-reset", bytes.NewReader([]byte(`{"password":"correct-horse-battery"}`)))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	adminAuthMiddleware(factoryResetHandler)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if managers.Settings.IsSetupDone() {
		t.Error("expected the setup to be open again after the reset")
	}

	f.mu.Lock()
	stops, logouts := f.stops, f.logouts
	f.mu.Unlock()
	if stops == 0 {
		t.Error("expected the factory reset to stop the tailnet node")
	}
	if logouts == 0 {
		t.Error("expected the factory reset to log the tailnet node out (and wipe data/tailscale)")
	}
	if active, _, _, _ := pileus.PairingStatus(); active {
		t.Errorf("pairing code %s minted before the reset is still pending after it", code)
	}
}
