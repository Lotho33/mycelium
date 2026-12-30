package managers

import (
	"testing"
	"time"
)

// A device already paired on an invite that has reached InviteMaxDevices
// re-installs the app and retries with the same code: the invite is neither
// revoked nor expired, and the device is already in the devices column, so
// UseInvite must pair it again. Invite.Active() folds the device cap into the
// validity check, so UseInvite returned false before the "same device pairing
// again" branch: the client shows "invalid code" while the dashboard still
// lists the invite as 10/10, not revoked, not expired.
func TestUseInviteAlreadyPairedDeviceAtCapRePairs(t *testing.T) {
	m := NewDBManager(newTestDB(t, InvitesSchema))
	if err := m.CreateInvite("FULLCAPXX", "casa", "", "", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < InviteMaxDevices; i++ {
		if !m.UseInvite("FULLCAPXX", string(rune('a'+i))) {
			t.Fatalf("device %d refused while under the cap", i)
		}
	}
	if !m.UseInvite("fullcapxx", "c") {
		t.Fatalf("a device already on a full invite was refused; devices = %v", inviteDevices(t, m, "FULLCAPXX"))
	}
	// A brand-new device still must not get in past the cap.
	if m.UseInvite("FULLCAPXX", "brand-new") {
		t.Fatal("more devices than InviteMaxDevices")
	}
	if got := inviteDevices(t, m, "FULLCAPXX"); len(got) != InviteMaxDevices {
		t.Fatalf("devices = %v, want %d", got, InviteMaxDevices)
	}
}

func inviteDevices(t *testing.T, m *DBManager, code string) []string {
	t.Helper()
	inv, ok, err := m.GetInvite(code)
	if err != nil || !ok {
		t.Fatalf("get invite %s: ok=%v err=%v", code, ok, err)
	}
	return inv.Devices
}
