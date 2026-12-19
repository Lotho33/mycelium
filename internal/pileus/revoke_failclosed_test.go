package pileus

import (
	"database/sql"
	"testing"

	"mycelium/internal/managers"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	_ "modernc.org/sqlite"
)

// openRevokedTestDB points managers.DB at a throwaway in-memory sqlite
// database (the minimal pileus_devices schema, see testDeviceSchema) and
// returns the handle so a test can close or replace it to simulate DB
// failures; cleanup restores the previous global.
func openRevokedTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(testDeviceSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() {
		db.Close()
		managers.DB = prev
	})
	return db
}

// A DB error while reading the device row fails closed: AuthorizeDevice
// answers Internal and never reaches the upsert, so a revoked device's row
// stays untouched.
func TestAuthorizeDeviceDBErrorFailClosed(t *testing.T) {
	db := openRevokedTestDB(t)
	h := testAuthHandler()

	code, _ := GeneratePairingCode()
	if _, err := h.AuthorizeDevice(t.Context(), &gen.AuthorizeDeviceRequest{
		DeviceId: "device-failclosed",
		PinHash:  code,
	}); err != nil {
		t.Fatalf("initial pairing failed: %v", err)
	}
	if err := RevokeDevice("device-failclosed"); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}

	// Simulate a transient read failure by swapping managers.DB for a closed
	// database for the duration of the call.
	closed, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db to close: %v", err)
	}
	if err := closed.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(closed)
	t.Cleanup(func() { managers.DB = prev })

	code2, _ := GeneratePairingCode()
	_, err = h.AuthorizeDevice(t.Context(), &gen.AuthorizeDeviceRequest{
		DeviceId: "device-failclosed",
		PinHash:  code2,
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("AuthorizeDevice: got %v (%v), want Internal", status.Code(err), err)
	}

	// The failed call must not have touched the revoked row.
	managers.DB = prev
	var revokedAt sql.NullString
	if err := db.QueryRow(`SELECT revoked_at FROM pileus_devices WHERE device_id=?`, "device-failclosed").Scan(&revokedAt); err != nil {
		t.Fatalf("query revoked row: %v", err)
	}
	if !revokedAt.Valid {
		t.Fatal("revoked_at was cleared by a failed AuthorizeDevice")
	}
}

// Without any DB error, a revoked device stays rejected with PermissionDenied
// and its revoked_at stays set.
func TestAuthorizeDeviceRevokedDeviceStillRejected(t *testing.T) {
	openRevokedTestDB(t)
	h := testAuthHandler()

	code, _ := GeneratePairingCode()
	if _, err := h.AuthorizeDevice(t.Context(), &gen.AuthorizeDeviceRequest{
		DeviceId: "device-revoked-again",
		PinHash:  code,
	}); err != nil {
		t.Fatalf("initial pairing failed: %v", err)
	}
	if err := RevokeDevice("device-revoked-again"); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}

	code2, _ := GeneratePairingCode()
	_, err := h.AuthorizeDevice(t.Context(), &gen.AuthorizeDeviceRequest{
		DeviceId: "device-revoked-again",
		PinHash:  code2,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("AuthorizeDevice: got %v (%v), want PermissionDenied", status.Code(err), err)
	}

	exists, revoked, err := deviceRevoked("device-revoked-again")
	if err != nil {
		t.Fatalf("deviceRevoked: %v", err)
	}
	if !exists || !revoked {
		t.Fatalf("revoked device row lost: exists=%v revoked=%v", exists, revoked)
	}
}

// A never-before-seen device pairs normally: no row yet (exists=false,
// err=nil), then the insert creates it unrevoked.
func TestAuthorizeDeviceUnknownDevicePairs(t *testing.T) {
	openRevokedTestDB(t)
	h := testAuthHandler()

	exists, revoked, err := deviceRevoked("device-unseen")
	if err != nil || exists || revoked {
		t.Fatalf("deviceRevoked on unknown id: exists=%v revoked=%v err=%v", exists, revoked, err)
	}

	code, _ := GeneratePairingCode()
	resp, err := h.AuthorizeDevice(t.Context(), &gen.AuthorizeDeviceRequest{
		DeviceId: "device-unseen",
		PinHash:  code,
	})
	if err != nil {
		t.Fatalf("AuthorizeDevice: unexpected error: %v", err)
	}
	if resp.DeviceJwt == "" {
		t.Fatal("AuthorizeDevice: empty JWT in response")
	}

	exists, revoked, err = deviceRevoked("device-unseen")
	if err != nil || !exists || revoked {
		t.Fatalf("new device row: exists=%v revoked=%v err=%v", exists, revoked, err)
	}
}
