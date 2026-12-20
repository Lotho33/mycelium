package backup

import (
	"bytes"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// TestAuditRestoreRevivesRevokedDevices: a backup taken while a device is
// still paired must not resurrect it when it is restored after the admin
// revoked it (revoked_at set, token_gen rotated, like pileus.RevokeDevice).
func TestAuditRestoreRevivesRevokedDevices(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() {
		core.BasePath, managers.DB = oldBase, oldDB
		managers.Settings.Load()
	})

	// A server with two paired devices; the backup is taken while both are
	// still active.
	newServer(t, map[string]any{"pileus_jwt_secret": "jwt"})
	exec(t, `INSERT INTO pileus_devices(device_id, label, token_gen) VALUES('d1','TV','gen-1')`)
	exec(t, `INSERT INTO pileus_devices(device_id, label, token_gen) VALUES('d2','Phone','gen-2')`)

	var file bytes.Buffer
	if err := Export(&file, ""); err != nil {
		t.Fatalf("Export: %v", err)
	}

	// After the backup the admin revokes d1 and unpairs d2.
	exec(t, `UPDATE pileus_devices SET revoked_at=CURRENT_TIMESTAMP, token_gen='gen-r1' WHERE device_id='d1'`)
	exec(t, `DELETE FROM pileus_devices WHERE device_id='d2'`)

	if _, err := Stage(bytes.NewReader(file.Bytes()), ""); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := Schedule(Selection{SecDevices: {itemAll}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()

	var revoked int
	var gen string
	if err := managers.DB.QueryRow(`SELECT revoked_at IS NOT NULL, token_gen FROM pileus_devices WHERE device_id='d1'`).Scan(&revoked, &gen); err != nil {
		t.Fatalf("d1 row: %v", err)
	}
	if revoked != 1 {
		t.Error("the restore revived the revoked device d1")
	}
	if gen != "gen-r1" {
		t.Errorf("d1 token_gen = %q, want gen-r1 (the revocation's rotation must survive)", gen)
	}
	// d2 is gone locally and comes back from the backup: restoring devices
	// that are not revoked here must still work.
	if n := countRows(t, `SELECT COUNT(*) FROM pileus_devices WHERE device_id='d2' AND revoked_at IS NULL`); n != 1 {
		t.Error("d2 not imported from the backup")
	}
}
