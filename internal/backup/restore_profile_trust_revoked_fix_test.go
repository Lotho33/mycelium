package backup

import (
	"bytes"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// TestAuditRestoreRevivesRevokedDeviceProfileTrust: a backup taken while a
// device is still paired and trusted for a PIN-protected profile must not
// bring that trust back when the devices+profiles sections are restored after
// the admin revoked the device. pileus.RevokeDevice drops every trust row of
// the device (forgetDeviceAccess), and only UnrevokeDevice lets it pair again:
// a trust row resurrected here would let the device reach the profile without
// the PIN as soon as it re-pairs, and would reappear in ListProfilesAdmin.
func TestAuditRestoreRevivesRevokedDeviceProfileTrust(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() {
		core.BasePath, managers.DB = oldBase, oldDB
		managers.Settings.Load()
	})

	// A server with a PIN-protected profile trusted by two devices; the
	// backup is taken here.
	newServer(t, map[string]any{"pileus_jwt_secret": "jwt"})
	exec(t, `INSERT INTO pileus_devices(device_id, label, token_gen) VALUES('d1','TV','gen-1')`)
	exec(t, `INSERT INTO pileus_devices(device_id, label, token_gen) VALUES('d2','Phone','gen-2')`)
	exec(t, `INSERT INTO pileus_profiles(profile_id, device_id, name, access_pin_hash) VALUES('p1','d1','Anna','hash')`)
	exec(t, `INSERT INTO pileus_profile_trust(device_id, profile_id) VALUES('d1','p1')`)
	exec(t, `INSERT INTO pileus_profile_trust(device_id, profile_id) VALUES('d2','p1')`)

	var file bytes.Buffer
	if err := Export(&file, ""); err != nil {
		t.Fatalf("Export: %v", err)
	}

	// After the backup the admin revokes the TV (as RevokeDevice does:
	// revoked_at + a new token_gen, and every trust row of that device).
	exec(t, `UPDATE pileus_devices SET revoked_at=CURRENT_TIMESTAMP, token_gen='gen-r1' WHERE device_id='d1'`)
	exec(t, `DELETE FROM pileus_profile_trust WHERE device_id='d1'`)
	if n := countRows(t, `SELECT COUNT(*) FROM pileus_profile_trust WHERE device_id='d1'`); n != 0 {
		t.Fatalf("setup: d1 still trusted (%d rows)", n)
	}

	if _, err := Stage(bytes.NewReader(file.Bytes()), ""); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := Schedule(Selection{SecProfiles: {"p1"}, SecDevices: {itemAll}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()

	if n := countRows(t, `SELECT COUNT(*) FROM pileus_profile_trust WHERE device_id='d1'`); n != 0 {
		t.Errorf("restore resurrected pileus_profile_trust for locally revoked device d1 (rows=%d); UnrevokeDevice would bypass p1's PIN", n)
	}
	// The trust of the device that is not revoked here must still be imported.
	if n := countRows(t, `SELECT COUNT(*) FROM pileus_profile_trust WHERE device_id='d2' AND profile_id='p1'`); n != 1 {
		t.Errorf("trust rows of the active device d2 = %d, want 1", n)
	}
}
