package managers

import "testing"

// A finished episode must not be un-completed by the server's own estimate.
// StreamSession.RecordFetch passes TotalSec == 0 when the stream reports no
// duration (direct_stream, HLS without a total), and that "unknown" was written
// as is_completed = 0 — pushing a watched episode back into Continue Watching.
func TestUpdateProgressPosition_UnknownDurationKeepsCompleted(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	if err := m.UpsertProgress("c", "p", "ep1", "s1", "series", "Ep1", "poster", 950, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}
	// The client has been silent long enough for the estimate to be allowed.
	if _, err := db.Exec(`UPDATE watch_history SET last_updated=datetime('now','-5 minutes')`); err != nil {
		t.Fatal(err)
	}

	if err := m.UpdateProgressPosition("c", "p", "ep1", 300, 0); err != nil {
		t.Fatalf("UpdateProgressPosition: %v", err)
	}

	var total float64
	var completed bool
	if err := db.QueryRow(`SELECT total_time, is_completed FROM watch_history WHERE client_id='c' AND provider_id='p' AND playable_id='ep1'`).Scan(&total, &completed); err != nil {
		t.Fatalf("query: %v", err)
	}
	if total != 1000 {
		t.Fatalf("total_time must survive an unknown duration, got %v", total)
	}
	if !completed {
		t.Fatalf("finished episode un-completed by an unknown-duration estimate: is_completed=0, progress=%v/%v, back in continue watching", 300.0, total)
	}

	entries, err := m.GetContinueWatchingFor("c", 20, "", "")
	if err != nil {
		t.Fatalf("GetContinueWatchingFor: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("want the finished episode out of Continue Watching, got %d entries", len(entries))
	}
}

// The guard is scoped to an unknown duration: with a known total the estimate
// still tracks the row's completion state in both directions.
func TestUpdateProgressPosition_KnownDurationStillTracksCompleted(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	if err := m.UpsertProgress("c", "p", "ep1", "", "", "Ep1", "", 950, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}
	if _, err := db.Exec(`UPDATE watch_history SET last_updated=datetime('now','-5 minutes')`); err != nil {
		t.Fatal(err)
	}

	if err := m.UpdateProgressPosition("c", "p", "ep1", 300, 1000); err != nil {
		t.Fatalf("UpdateProgressPosition: %v", err)
	}
	var completed bool
	if err := db.QueryRow(`SELECT is_completed FROM watch_history WHERE playable_id='ep1'`).Scan(&completed); err != nil {
		t.Fatalf("query: %v", err)
	}
	if completed {
		t.Fatalf("want is_completed=false at 30%% of a known 1000s total, got true")
	}

	if _, err := db.Exec(`UPDATE watch_history SET last_updated=datetime('now','-5 minutes')`); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateProgressPosition("c", "p", "ep1", 950, 1000); err != nil {
		t.Fatalf("UpdateProgressPosition: %v", err)
	}
	if err := db.QueryRow(`SELECT is_completed FROM watch_history WHERE playable_id='ep1'`).Scan(&completed); err != nil {
		t.Fatalf("query: %v", err)
	}
	if !completed {
		t.Fatalf("want is_completed=true at 95%% of a known 1000s total, got false")
	}
}
