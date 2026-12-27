package pileus

// deleteProfile removes the profile row, the PIN trusts, the downloads,
// "La mia lista" and the plugin secrets. watch_history is keyed on the very
// same id (client_id = profile_id, see MediaHandler.UpdateProgress) and is
// profile-owned data everywhere else (the dashboard wipe and the factory
// reset delete it with the profiles, the backup copies it per profile), so
// its rows must go with the profile too: otherwise a deleted profile keeps
// its titles on the server and FollowedSeries — which reads watch_history
// with no owner filter — keeps checking series nobody follows. Same gap in
// DeleteDevice, whose history belongs to a profile-less client keyed on
// device_id.

import (
	"database/sql"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// setupDeleteHistoryTestDB: profiles "fam"/"me" of device "tv", plus the
// tables deleteProfile and DeleteDevice touch, one watch_history row per
// owner ("fam", "me" and the profile-less device "tv"). core.BasePath is
// redirected so nothing writes to the developer's data/.
func setupDeleteHistoryTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(testPinSchema + managers.MyListSchema + managers.PlaylistsSchema + newEpWatchHistory); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO pileus_devices(device_id,label) VALUES('tv','TV salotto')`,
		`INSERT INTO pileus_profiles(profile_id,device_id,name) VALUES('fam','tv','Famiglia'),('me','tv','Personale')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, owner := range []string{"fam", "me", "tv"} {
		if _, err := db.Exec(
			`INSERT INTO watch_history(client_id,provider_id,playable_id,title) VALUES(?,'p','ep1','Serie')`,
			owner); err != nil {
			t.Fatal(err)
		}
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	prevBase := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() {
		db.Close()
		managers.DB = prev
		core.BasePath = prevBase
	})
	return db
}

func countHistory(t *testing.T, db *sql.DB, clientID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM watch_history WHERE client_id=?`, clientID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAuditDeleteProfileKeepsWatchHistory(t *testing.T) {
	db := setupDeleteHistoryTestDB(t)

	if err := deleteProfile("fam"); err != nil {
		t.Fatal(err)
	}
	if n := countHistory(t, db, "fam"); n != 0 {
		t.Errorf("deleteProfile left %d watch_history rows of the deleted profile", n)
	}
	// Control: the surviving profile keeps its own history.
	if n := countHistory(t, db, "me"); n != 1 {
		t.Errorf("watch_history rows of the surviving profile = %d, want 1", n)
	}
}

// The same for a forgotten device: its profile-less history goes with it.
func TestAuditDeleteDeviceKeepsWatchHistory(t *testing.T) {
	db := setupDeleteHistoryTestDB(t)

	if err := DeleteDevice("tv"); err != nil {
		t.Fatal(err)
	}
	if n := countHistory(t, db, "tv"); n != 0 {
		t.Errorf("DeleteDevice left %d watch_history rows of the deleted device", n)
	}
	if n := countHistory(t, db, "fam"); n != 1 {
		t.Errorf("watch_history rows of a profile of that device = %d, want 1", n)
	}
}
