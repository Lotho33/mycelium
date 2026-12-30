package pileus

// "La mia lista" e le playlist di un client SENZA profilo stanno in my_list /
// playlists con owner_id = device_id (stessa regola di watch_history.client_id,
// vedi myListOwner e PlaylistsSchema). DeleteDevice cancella il dispositivo, i
// download e la cronologia di quel device_id, ma non le due liste: i titoli e le
// playlist RESTANO nel database per sempre, con un id che newID() non riusa mai,
// quindi nessun codice potrà più raggiungerle né cancellarle. deleteProfile
// fa già la cosa giusta (DeleteMyListForOwner + deletePlaylistsForOwner), e il
// wipe della dashboard e il factory reset coprono solo il caso «tutti».

import (
	"database/sql"
	"testing"
)

// seedOwnedLists: one my_list row and one playlist per owner ("fam", "me", "tv"),
// the last being the profile-less device.
func seedOwnedLists(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, owner := range []string{"fam", "me", "tv"} {
		if _, err := db.Exec(
			`INSERT INTO my_list(owner_id,plugin_id,media_id,title,added_at) VALUES(?,'p','m1','Titolo',1)`,
			owner); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(
			`INSERT INTO playlists(id,owner_id,plugin_id,name,updated_at) VALUES(?,?,'p','Lista',1)`,
			"pl-"+owner, owner); err != nil {
			t.Fatal(err)
		}
	}
}

func countOwned(t *testing.T, db *sql.DB, table, owner string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE owner_id=?`, owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAuditDeleteDeviceRemovesDeviceOwnedMyListAndPlaylists(t *testing.T) {
	db := setupDeleteHistoryTestDB(t)
	seedOwnedLists(t, db)

	if err := DeleteDevice("tv"); err != nil {
		t.Fatal(err)
	}
	if n := countHistory(t, db, "tv"); n != 0 {
		t.Errorf("control arm: DeleteDevice left %d watch_history rows of the deleted device", n)
	}
	if n := countOwned(t, db, "my_list", "tv"); n != 0 {
		t.Errorf("AUDIT PROOF: DeleteDevice left %d my_list rows owned by the deleted device "+
			"(managers.DeleteMyListForOwner is never called); the rows are unreachable forever "+
			"— device ids are never reused", n)
	}
	if n := countOwned(t, db, "playlists", "tv"); n != 0 {
		t.Errorf("AUDIT PROOF: DeleteDevice left %d playlists owned by the deleted device "+
			"(deletePlaylistsForOwner is never called)", n)
	}
	// The profiles of that device keep their own lists.
	for _, owner := range []string{"fam", "me"} {
		if n := countOwned(t, db, "my_list", owner); n != 1 {
			t.Errorf("my_list rows of the surviving profile %q = %d, want 1", owner, n)
		}
		if n := countOwned(t, db, "playlists", owner); n != 1 {
			t.Errorf("playlists of the surviving profile %q = %d, want 1", owner, n)
		}
	}
}

// Control arm: deleteProfile already takes both lists with the profile.
func TestAuditDeleteProfileRemovesOwnedMyListAndPlaylists(t *testing.T) {
	db := setupDeleteHistoryTestDB(t)
	seedOwnedLists(t, db)

	if err := deleteProfile("fam"); err != nil {
		t.Fatal(err)
	}
	if n := countOwned(t, db, "my_list", "fam"); n != 0 {
		t.Errorf("deleteProfile left %d my_list rows", n)
	}
	if n := countOwned(t, db, "playlists", "fam"); n != 0 {
		t.Errorf("deleteProfile left %d playlists", n)
	}
}
