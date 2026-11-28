package pileus

import (
	"database/sql"
	"testing"
	"time"

	"mycelium/internal/managers"
)

func TestVerifyPairingCode_Invite(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(managers.InvitesSchema); err != nil {
		t.Fatal(err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() { db.Close(); managers.DB = prev })

	code := NewInviteCode()
	if len(code) != InviteCodeLen {
		t.Fatalf("code %q", code)
	}
	_ = managers.DB.CreateInvite(code, "", "", "", time.Now().Add(time.Hour))
	if !VerifyPairingCode(code, "dev-a") || !VerifyPairingCode(code, "dev-b") {
		t.Fatal("invite code refused")
	}
	if VerifyPairingCode("WRONGCODE1", "dev-c") {
		t.Fatal("wrong code accepted")
	}
}
