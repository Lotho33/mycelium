package managers

import "testing"

// A report whose duration is unknown must not un-complete a finished title.
// TotalDuration is client-controlled: a plugin/stream with no duration metadata
// (or a heartbeat that carries none) sends 0, and UpsertProgress kept the
// stored total_time (keep-if-empty) while writing is_completed = 0 anyway — the
// row then claimed 950/1000 watched but "unfinished", and the title came back
// in Continue Watching. Same guard as UpdateProgressPosition.
func TestUpsertProgress_UnknownDurationKeepsCompleted(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	if err := m.UpsertProgress("c", "p", "ep1", "s1", "series", "Ep1", "poster", 950, 1000, 0, nil, "", 0, 1, 1, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}
	// Duration-less report for the same episode.
	if err := m.UpsertProgress("c", "p", "ep1", "s1", "series", "Ep1", "poster", 950, 0, 0, nil, "", 0, 1, 1, 0); err != nil {
		t.Fatalf("duration-less UpsertProgress: %v", err)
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
		t.Fatalf("BUG: finished episode un-completed by a duration-less report: row says 950/1000 watched but is_completed=0")
	}

	entries, err := m.GetContinueWatchingFor("c", 20, "", "")
	if err != nil {
		t.Fatalf("GetContinueWatchingFor: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("BUG: finished episode back in Continue Watching (%d entries)", len(entries))
	}
}

// The guard is scoped to an unknown duration: with a known total, a report from
// further back (a rewatch) still clears the completion flag.
func TestUpsertProgress_KnownDurationStillClearsCompleted(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	if err := m.UpsertProgress("c", "p", "mov", "", "", "Movie", "poster", 950, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}
	if err := m.UpsertProgress("c", "p", "mov", "", "", "Movie", "poster", 10, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("rewatch UpsertProgress: %v", err)
	}

	var total float64
	var completed bool
	if err := db.QueryRow(`SELECT total_time, is_completed FROM watch_history WHERE client_id='c' AND provider_id='p' AND playable_id='mov'`).Scan(&total, &completed); err != nil {
		t.Fatalf("query: %v", err)
	}
	if completed {
		t.Fatalf("want is_completed=false after a rewatch at 1%% of a known 1000s total, got true")
	}
	if total != 1000 {
		t.Fatalf("total_time must be kept, got %v", total)
	}
}
