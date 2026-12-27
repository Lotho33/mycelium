package backup

import (
	"bytes"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// TestAuditRestoreKeepsLocalTokenGenOfAnActiveDevice: the devices section must
// not roll a device this server already knows back to the backup's generation.
// A re-pairing (or «Rigenera token») rotates token_gen without touching
// revoked_at, so the row is not skipped by the "revoked stays revoked" rule;
// overwriting token_gen would invalidate the JWT the client carries and sign
// it out. A device that is not here at all is still imported whole, with the
// backup's generation.
func TestAuditRestoreKeepsLocalTokenGenOfAnActiveDevice(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() {
		core.BasePath, managers.DB = oldBase, oldDB
		managers.Settings.Load()
	})

	// A server with the TV paired and a phone; the backup is taken here.
	newServer(t, map[string]any{"pileus_jwt_secret": "jwt"})
	exec(t, `INSERT INTO pileus_devices(device_id, label, token_gen) VALUES('d1','TV','gen-A')`)
	exec(t, `INSERT INTO pileus_devices(device_id, label, token_gen) VALUES('d2','Phone','gen-2')`)

	var file bytes.Buffer
	if err := Export(&file, ""); err != nil {
		t.Fatalf("Export: %v", err)
	}

	// After the backup: the TV re-pairs (new generation, still active) and the
	// phone is unpaired from this server.
	exec(t, `UPDATE pileus_devices SET token_gen='gen-B', last_seen_at=CURRENT_TIMESTAMP WHERE device_id='d1'`)
	exec(t, `DELETE FROM pileus_devices WHERE device_id='d2'`)

	if _, err := Stage(bytes.NewReader(file.Bytes()), ""); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := Schedule(Selection{SecDevices: {itemAll}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()

	var gen string
	var revoked int
	if err := managers.DB.QueryRow(`SELECT token_gen, revoked_at IS NOT NULL FROM pileus_devices WHERE device_id='d1'`).Scan(&gen, &revoked); err != nil {
		t.Fatalf("d1 row: %v", err)
	}
	if gen != "gen-B" {
		t.Errorf("d1 token_gen = %q, want gen-B: the restore rolled an active, re-paired device back to the backup's generation, invalidating its JWT", gen)
	}
	if revoked != 0 {
		t.Error("d1 is revoked after the restore, want it still active")
	}
	// The phone is gone locally: it comes back with the backup's generation.
	if err := managers.DB.QueryRow(`SELECT token_gen FROM pileus_devices WHERE device_id='d2'`).Scan(&gen); err != nil {
		t.Fatalf("d2 row: %v", err)
	}
	if gen != "gen-2" {
		t.Errorf("d2 token_gen = %q, want gen-2 (a device the import adds keeps the backup's generation)", gen)
	}
}
