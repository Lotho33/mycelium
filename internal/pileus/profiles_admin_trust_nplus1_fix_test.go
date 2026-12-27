package pileus

// The dashboard's SSE watcher renders listPileusProfiles every 1.5 s: one
// query per profile for its trusted devices made the cost of every tick grow
// with the number of profiles. This counts the statements one call runs.

import (
	"fmt"
	"testing"
)

// ListProfilesAdmin must read the trusts in a single query, not one per
// profile, and still report every profile's devices and PIN state.
func TestFix_ListProfilesAdmin_TwoStatementsNotOnePerProfile(t *testing.T) {
	const profiles = 12
	db, log := setupQueryLogDB(t)

	for i := 0; i < profiles; i++ {
		id := fmt.Sprintf("nb%d", i)
		if err := insertProfile("nb-device", id, fmt.Sprintf("Profilo %d", i), "", "{}"); err != nil {
			t.Fatalf("insertProfile %s: %v", id, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO pileus_devices(device_id,label) VALUES('tv1','Salotto'),('tv2','Camera')`); err != nil {
		t.Fatalf("insert devices: %v", err)
	}
	if err := trustDevice("tv1", "nb2"); err != nil {
		t.Fatalf("trustDevice tv1: %v", err)
	}
	if err := trustDevice("tv2", "nb7"); err != nil {
		t.Fatalf("trustDevice tv2: %v", err)
	}
	// A trust with no device row: the LEFT JOIN must still report it.
	if err := trustDevice("tv-gone", "nb7"); err != nil {
		t.Fatalf("trustDevice tv-gone: %v", err)
	}

	// Everything above is setup; count only the call under test.
	log.reset()
	list, err := ListProfilesAdmin()
	if err != nil {
		t.Fatalf("ListProfilesAdmin: %v", err)
	}
	if len(list) != profiles {
		t.Fatalf("ListProfilesAdmin: %d profiles, want %d", len(list), profiles)
	}

	byID := map[string]AdminProfileInfo{}
	for _, p := range list {
		byID[p.ProfileID] = p
		// Same JSON as before: an empty list, never null.
		if p.TrustedDevices == nil {
			t.Fatalf("profile %s: TrustedDevices is nil, want an empty slice", p.ProfileID)
		}
	}
	if p := byID["nb2"]; len(p.TrustedDevices) != 1 || p.TrustedDevices[0].DeviceID != "tv1" || p.TrustedDevices[0].Label != "Salotto" {
		t.Fatalf("profile nb2 trusted devices = %+v, want one device tv1 labelled Salotto", p.TrustedDevices)
	}
	got := byID["nb7"].TrustedDevices
	if len(got) != 2 {
		t.Fatalf("profile nb7 trusted devices = %+v, want tv2 and tv-gone", got)
	}
	for _, d := range got {
		if d.DeviceID == "tv-gone" && d.Label != "" {
			t.Fatalf("trust without a device row got label %q, want empty", d.Label)
		}
	}
	if len(byID["nb0"].TrustedDevices) != 0 {
		t.Fatalf("profile nb0 has no trust, got %+v", byID["nb0"].TrustedDevices)
	}

	all := log.all()
	if len(all) != 2 {
		t.Fatalf("ListProfilesAdmin with %d profiles ran %d statements, want 2 (profiles + one trust join):\n%q", profiles, len(all), all)
	}
	if log.count("pileus_profile_trust") != 1 {
		t.Fatalf("pileus_profile_trust read %d times, want 1", log.count("pileus_profile_trust"))
	}
}
