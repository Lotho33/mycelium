package pileus

import (
	"context"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"

	"mycelium/internal/managers"
)

// The calendar answer is per profile: the plugin is called with profileID and
// reads it with mycelium.context.get_profile_id(). The cache key must carry it
// too, or profile B is served the answer built for profile A.
const profileCalendarPlugin = `
	function calendar(args)
		local p = mycelium.context.get_profile_id()
		return {
			{ id = "ep_" .. p, title = "ep di " .. p, media_type = "episode",
			  series_id = "show1", release_at = "2026-11-26", available = false },
		}
	end`

func resetCalendarCache(t *testing.T) {
	t.Helper()
	calendarMu.Lock()
	calendarCache = map[string]calendarCacheEntry{}
	calendarMu.Unlock()
}

func TestPluginCalendarCacheIsPerProfile(t *testing.T) {
	resetCalendarCache(t)
	loadCalendarPlugin(t, "t.calprof", profileCalendarPlugin)
	from := time.Date(2026, 11, 24, 0, 0, 0, 0, time.Local)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	a, okA := pluginCalendar(context.Background(), "t.calprof", from, to, []string{"show1"}, "profA")
	if !okA || len(a) != 1 || a[0].Item.GetId() != "ep_profA" {
		t.Fatalf("profilo A: entries = %v (ok=%v)", a, okA)
	}
	b, okB := pluginCalendar(context.Background(), "t.calprof", from, to, []string{"show1"}, "profB")
	if !okB || len(b) != 1 || b[0].Item.GetId() != "ep_profB" {
		t.Fatalf("profilo B riceve la risposta di A: entries = %v", b)
	}
}

func TestGetCalendarNotSharedBetweenProfiles(t *testing.T) {
	db := setupNewEpisodesDB(t)
	if _, err := db.Exec(testProfileSchema); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"profA", "profB"} {
		if _, err := db.Exec(`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES (?, 'tv', ?)`, p, p); err != nil {
			t.Fatal(err)
		}
		// Same followed series: the follows hash does not tell the profiles apart.
		if err := managers.DB.AddToMyList(p, managers.MyListEntry{PluginID: "t.calprof", MediaID: "show1", MediaType: "series"}); err != nil {
			t.Fatal(err)
		}
	}
	resetCalendarCache(t)
	loadCalendarPlugin(t, "t.calprof", profileCalendarPlugin)

	profileCtx := func(pid string) context.Context {
		return context.WithValue(context.WithValue(context.Background(), ctxKeyDeviceID{}, "tv"), ctxKeyProfileID{}, pid)
	}
	h := &MediaHandler{}
	req := &gen.CalendarRequest{PluginId: "t.calprof", From: "2026-11-24", To: "2026-11-30"}

	a, err := h.GetCalendar(profileCtx("profA"), req)
	if err != nil || len(a.Entries) != 1 || a.Entries[0].Item.GetId() != "ep_profA" {
		t.Fatalf("profilo A: entries = %v, err = %v", a.GetEntries(), err)
	}
	b, err := h.GetCalendar(profileCtx("profB"), req)
	if err != nil || len(b.Entries) != 1 || b.Entries[0].Item.GetId() != "ep_profB" {
		t.Fatalf("profilo B riceve la calendar di A: entries = %v, err = %v", b.GetEntries(), err)
	}
}
