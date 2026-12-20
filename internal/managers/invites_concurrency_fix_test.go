package managers

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Several devices of the same person pair the same invite at the same instant
// (phone and TV, or two clients retrying in parallel): every pairing that was
// accepted must be recorded on the invite. UseInvite reads the devices column
// and writes it back, so a read-modify-write that is not atomic tells a device
// the pairing succeeded and then drops it: DELETE /admin/pileus/invites/{code}
// ?devices=1 only revokes what is in the column, and InviteMaxDevices stops
// counting the devices that were lost.
func TestUseInviteConcurrentPairingKeepsEveryDevice(t *testing.T) {
	// A file, not :memory: — every pooled connection needs the same database.
	db, err := openSQLite(filepath.Join(t.TempDir(), "invites.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(InvitesSchema); err != nil {
		t.Fatal(err)
	}
	m := NewDBManager(db)

	const concurrency = 8 // under InviteMaxDevices: every pairing may succeed
	for round := 0; round < 5; round++ {
		code := fmt.Sprintf("CONCURRENT%02d", round)
		if err := m.CreateInvite(code, "casa", "", "", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		accepted := make([]bool, concurrency)
		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start // all of them read the invite before any writes it back
				accepted[i] = m.UseInvite(code, fmt.Sprintf("dev-%02d", i))
			}(i)
		}
		close(start)
		wg.Wait()

		inv, ok, err := m.GetInvite(code)
		if err != nil || !ok {
			t.Fatalf("round %d: get invite: ok=%v err=%v", round, ok, err)
		}
		recorded := make(map[string]bool, len(inv.Devices))
		for _, d := range inv.Devices {
			recorded[d] = true
		}
		taken, lost := 0, 0
		for i := 0; i < concurrency; i++ {
			if !accepted[i] {
				continue
			}
			taken++
			if d := fmt.Sprintf("dev-%02d", i); !recorded[d] {
				lost++
				t.Errorf("round %d: UseInvite accepted device %s but it is NOT recorded; stored devices = %v", round, d, inv.Devices)
			}
		}
		if taken != concurrency {
			t.Errorf("round %d: %d of %d concurrent pairings accepted, want %d", round, taken, concurrency, concurrency)
		}
		if lost > 0 {
			t.Fatalf("round %d: lost update: %d devices were told the pairing succeeded but are absent from pileus_invites.devices, so DELETE /admin/pileus/invites/{code}?devices=1 never revokes them", round, lost)
		}
	}
}
