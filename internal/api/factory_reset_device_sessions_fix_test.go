package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"mycelium/internal/managers"
)

// TestFactoryReset_RetiresDeletedDevicesProxySessions: the reset deletes every
// paired device, so the playback sessions and /proxy URLs those devices were
// handed must stop working at once, the way RevokeDevice does for a revoked
// device. Without that, a signed URL keeps serving a device that no longer
// exists until its signature expires (ProxyURLTTL, 48 h), and its playback
// lease never gets released.
func TestFactoryReset_RetiresDeletedDevicesProxySessions(t *testing.T) {
	setupFactoryResetTestDB(t) // seeds device dev1 / profile p1
	withTestBasePath(t)
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	seedAdminPassword(t, "correct-horse-battery")

	const uid = "factory-reset-device-sessions-uid"
	managers.Sessions.Register(uid, &managers.StreamSession{
		UserID:    "p1",
		ProfileID: "p1",
		DeviceID:  "dev1",
	})
	if _, ok := managers.PlaybackLeases.Claim("p1", "dev1"); !ok {
		t.Fatal("precondition failed: dev1 should take p1's lease")
	}
	t.Cleanup(func() {
		managers.PlaybackLeases.ReleaseDevice("dev1")
		managers.PlaybackLeases.Release("p1")
	})

	req := httptest.NewRequest(http.MethodPost, "/admin/factory-reset", bytes.NewReader([]byte(`{"password":"correct-horse-battery"}`)))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	adminAuthMiddleware(factoryResetHandler)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var devices int
	if err := managers.DB.QueryRow(`SELECT COUNT(*) FROM pileus_devices`).Scan(&devices); err != nil {
		t.Fatalf("count devices: %v", err)
	}
	if devices != 0 {
		t.Fatalf("precondition failed: expected the devices gone, got %d rows", devices)
	}

	// The device is deleted: its uid must be refused, not counted as unknown.
	w := httptest.NewRecorder()
	if _, ok := claimProxySession(w, uid); ok {
		t.Errorf("deleted device dev1 still claims its /proxy session after the reset (status %d: %s)", w.Code, w.Body.String())
	}
	// …and it must not hold p1's playback lease any more.
	if holder := managers.PlaybackLeases.Holder("p1", "another-device"); holder != "" {
		t.Errorf("deleted device %q still holds profile p1's playback lease after the reset", holder)
	}
}
