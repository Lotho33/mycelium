package managers

import (
	"testing"
	"time"
)

func TestInvites(t *testing.T) {
	m := NewDBManager(newTestDB(t, InvitesSchema))
	if err := m.CreateInvite("ABCDEFGHJK", "Mamma", "https://share.test/x", "sh1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !m.UseInvite(" abcdefghjk ", "phone") {
		t.Fatal("valid code refused (case and spaces are not significant)")
	}
	if !m.UseInvite("ABCDEFGHJK", "tv") || !m.UseInvite("ABCDEFGHJK", "phone") {
		t.Fatal("a second device, or the same one again, refused")
	}
	if m.UseInvite("ABCDEFGHJX", "x") || m.UseInvite("", "x") {
		t.Fatal("wrong code accepted")
	}
	inv, ok, _ := m.GetInvite("ABCDEFGHJK")
	if !ok || len(inv.Devices) != 2 || inv.Label != "Mamma" || inv.ShareURL != "https://share.test/x" {
		t.Fatalf("invite = %+v", inv)
	}
	was, ok, err := m.RevokeInvite("ABCDEFGHJK")
	if err != nil || !ok || len(was.Devices) != 2 || was.ShareID != "sh1" {
		t.Fatalf("revoke = %+v, %v, %v", was, ok, err)
	}
	if m.UseInvite("ABCDEFGHJK", "laptop") {
		t.Fatal("revoked invite still pairs")
	}

	// Expired.
	_ = m.CreateInvite("EXPIREDXXX", "", "", "", time.Now().Add(-time.Minute))
	if m.UseInvite("EXPIREDXXX", "x") {
		t.Fatal("expired invite pairs")
	}
	// Device cap.
	_ = m.CreateInvite("MANYDEVICE", "", "", "", time.Now().Add(time.Hour))
	for i := 0; i < InviteMaxDevices; i++ {
		if !m.UseInvite("MANYDEVICE", string(rune('a'+i))) {
			t.Fatalf("device %d refused", i)
		}
	}
	if m.UseInvite("MANYDEVICE", "one-more") {
		t.Fatal("more devices than InviteMaxDevices")
	}
	list, err := m.ListInvites(24 * time.Hour)
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
}
