package api

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"mycelium/internal/managers"
)

// setupInvitesDBWithTrigger like setupInvitesDB, but with a trigger that makes
// every insert into pileus_invites fail (a write error: SQLITE_BUSY, full
// disk…), so a share created by the API is never stored.
func setupInvitesDBWithTrigger(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(managers.InvitesSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER invite_no_insert BEFORE INSERT ON pileus_invites
		BEGIN SELECT RAISE(ABORT, 'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() { db.Close(); managers.DB = prev })
}

// The invite row is the only copy of the share id: when it isn't stored, the
// share just created has to be deleted best-effort, else the guest link stays
// acceptable in the tailnet forever and nothing can revoke it.
func TestCreateInvite_DeletesTheShareWhenTheRowIsNotStored(t *testing.T) {
	setupInvitesDBWithTrigger(t)
	withRemote(t, runningRemote())
	calls := fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-test")

	w, _ := doJSON(t, createInvite, http.MethodPost, "/admin/pileus/invites", `{"label":"Fratello"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if list, err := managers.DB.ListInvites(0); err != nil || len(list) != 0 {
		t.Fatalf("rows = %v %v", list, err)
	}
	want := []string{"POST /device/nNODE1CNTRL/device-invites", "DELETE /device-invites/inv42"}
	if strings.Join(*calls, ",") != strings.Join(want, ",") {
		t.Fatalf("the tailnet holds a device share (calls: %v) while the server stores no row carrying its id: the guest link can never be revoked", *calls)
	}
}
