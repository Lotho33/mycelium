package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"mycelium/internal/managers"
)

// A factory reset deletes the pileus_invites rows, and with them the only
// copy of the share ids of the Tailscale shares the server created for them:
// the share link the guest was sent stays acceptable, and the settings reset
// wipes the api token, so nothing could ever revoke it. The reset has to
// delete those shares through the API while the ids and the token are still
// there (docs/remote-access.md: "revoking deletes it").
func TestFactoryReset_RevokesTheTailscaleSharesItCreated(t *testing.T) {
	setupFactoryResetTestDB(t)
	withTestBasePath(t)
	if _, err := managers.DB.Exec(managers.InvitesSchema); err != nil {
		t.Fatalf("create invites schema: %v", err)
	}
	calls := fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-test")
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	seedAdminPassword(t, "correct-horse-battery")

	// One invite the server shared itself, one with a link the admin pasted.
	expires := time.Now().Add(inviteDefaultDays * 24 * time.Hour)
	if err := managers.DB.CreateInvite("AAAA1111BB", "Fratello", "https://login.tailscale.com/admin/invite/abc", "inv42", expires); err != nil {
		t.Fatalf("seed shared invite: %v", err)
	}
	if err := managers.DB.CreateInvite("CCCC2222DD", "Coinquilino", "https://login.tailscale.com/admin/invite/manual", "", expires); err != nil {
		t.Fatalf("seed pasted invite: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/factory-reset", bytes.NewReader([]byte(`{"password":"correct-horse-battery"}`)))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	adminAuthMiddleware(factoryResetHandler)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !slices.Contains(*calls, "DELETE /device-invites/inv42") {
		t.Errorf("expected the share of the deleted invite to be revoked, calls = %v", *calls)
	}
	for _, c := range *calls {
		if strings.Contains(c, "manual") {
			t.Errorf("a pasted link has no share to delete, calls = %v", *calls)
		}
	}
	var n int
	if err := managers.DB.QueryRow(`SELECT COUNT(*) FROM pileus_invites`).Scan(&n); err != nil {
		t.Fatalf("count invites: %v", err)
	}
	if n != 0 {
		t.Errorf("expected the invites to be gone, got %d rows", n)
	}
}
