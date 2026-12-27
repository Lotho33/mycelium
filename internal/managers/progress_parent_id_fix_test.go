package managers

import (
	"testing"
)

// A progress report that doesn't carry the series id (a plugin/entry point
// that doesn't know the parent) must not blank the parent_id of the row it
// updates: that row would escape the sibling DELETE (which filters on
// parent_id) and the series-scoped continue watching, and home would list the
// same series twice.
func TestUpsertProgress_BlankParentKeepsStoredParent(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	const clientID, providerID, parentID = "client1", "prov1", "series1"

	if err := m.UpsertProgress(clientID, providerID, "ep2", parentID, "Series", "Ep2", "poster2", 100, 1000, 0, nil, "", 0, 1, 2, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}

	// A heartbeat from a caller that only knows the media id: parentID "".
	if err := m.UpsertProgress(clientID, providerID, "ep2", "", "", "", "", 120, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("blank-parent UpsertProgress: %v", err)
	}

	var storedParent string
	if err := db.QueryRow(`SELECT parent_id FROM watch_history WHERE client_id=? AND provider_id=? AND playable_id=?`, clientID, providerID, "ep2").Scan(&storedParent); err != nil {
		t.Fatalf("query parent_id: %v", err)
	}
	if storedParent != parentID {
		t.Fatalf("parent_id blanked to %q by a report without it; want %q kept", storedParent, parentID)
	}

	// The row is still part of the series, so the next episode replaces it and
	// home doesn't show the series twice.
	if err := m.UpsertProgress(clientID, providerID, "ep3", parentID, "Series", "Ep3", "poster3", 10, 1000, 0, nil, "", 0, 1, 3, 0); err != nil {
		t.Fatalf("third UpsertProgress: %v", err)
	}

	var seriesRows []string
	rows, err := db.Query(`SELECT playable_id FROM watch_history WHERE client_id=? AND provider_id=? AND parent_id=? ORDER BY playable_id`, clientID, providerID, parentID)
	if err != nil {
		t.Fatalf("query series rows: %v", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan series rows: %v", err)
		}
		seriesRows = append(seriesRows, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("series rows: %v", err)
	}
	if len(seriesRows) != 1 || seriesRows[0] != "ep3" {
		t.Fatalf("want exactly one series row (ep3), got %v", seriesRows)
	}

	entries, err := m.GetContinueWatchingFor(clientID, 10, "", providerID)
	if err != nil {
		t.Fatalf("GetContinueWatchingFor: %v", err)
	}
	if len(entries) != 1 || entries[0].PlayableID != "ep3" {
		t.Fatalf("want home continue watching = [ep3], got %d entries: %v", len(entries), entries)
	}
}

// An item that never had a parent (a film, a live channel) keeps reporting
// "" — the stored value stays "".
func TestUpsertProgress_BlankParentStaysBlankForNonSeries(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	if err := m.UpsertProgress("client1", "prov1", "movie1", "", "", "Movie", "poster1", 100, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}
	if err := m.UpsertProgress("client1", "prov1", "movie1", "", "", "", "", 120, 1000, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Fatalf("second UpsertProgress: %v", err)
	}

	var storedParent string
	if err := db.QueryRow(`SELECT parent_id FROM watch_history WHERE client_id='client1' AND provider_id='prov1' AND playable_id='movie1'`).Scan(&storedParent); err != nil {
		t.Fatalf("query parent_id: %v", err)
	}
	if storedParent != "" {
		t.Fatalf("want parent_id '' for a film, got %q", storedParent)
	}
}

// A report that does carry a (possibly different) series id still replaces the
// stored one.
func TestUpsertProgress_NonBlankParentStillReplaces(t *testing.T) {
	db := newTestDB(t, "")
	m := NewDBManager(db)

	const clientID, providerID = "client1", "prov1"
	if err := m.UpsertProgress(clientID, providerID, "ep1", "series1", "Series", "Ep1", "poster1", 100, 1000, 0, nil, "", 0, 1, 1, 0); err != nil {
		t.Fatalf("seed UpsertProgress: %v", err)
	}
	if err := m.UpsertProgress(clientID, providerID, "ep1", "series2", "Other", "Ep1", "poster1", 120, 1000, 0, nil, "", 0, 1, 1, 0); err != nil {
		t.Fatalf("re-parent UpsertProgress: %v", err)
	}

	var storedParent string
	if err := db.QueryRow(`SELECT parent_id FROM watch_history WHERE client_id=? AND provider_id=? AND playable_id='ep1'`, clientID, providerID).Scan(&storedParent); err != nil {
		t.Fatalf("query parent_id: %v", err)
	}
	if storedParent != "series2" {
		t.Fatalf("want parent_id 'series2' after a report that carries it, got %q", storedParent)
	}
}
