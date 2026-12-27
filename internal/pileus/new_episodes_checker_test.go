package pileus

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// newEpDetailsLua is a throwaway plugin answering series details: the latest
// episode out (S2E5), or nothing for the "silent"/"junk" media ids. It never
// touches the network, so the checker runs entirely in-process.
const newEpDetailsLua = `
function get_details(args)
	local mid = args.media_id
	if mid == "silent" then
		return nil
	end
	if mid == "junk" then
		return 42
	end
	return {
		id = mid,
		title = "La serie di test",
		poster_url = "https://img.test/poster.jpg",
		fanart_url = "https://img.test/bg.jpg",
		plot = "Trama di prova",
		episode_numbering = "absolute",
		latest_episode = {
			season_number = 2,
			episode_number = 5,
			air_date = "2026-12-01",
		},
	}
end
`

// loadDetailsPlugin installs a throwaway Lua plugin that only answers the
// details entrypoint, the one the new-episode checker calls.
func loadDetailsPlugin(t *testing.T, id string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\npool_size: 1\nentrypoints:\n" +
		"  details: get_details\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(newEpDetailsLua), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
}

// TestSeriesCard checks the series card built from the plugin's details:
// the series' identity replaces the episode's, the episode fields, rank and
// badge are dropped, the rest of the card rides along.
func TestSeriesCard(t *testing.T) {
	lm := luaMeta{
		ID: "movie-1", Title: "Film", MediaType: "movie",
		PosterURL: "https://img.test/p.jpg", FanartURL: "https://img.test/b.jpg",
		Plot: "Trama", Genres: []string{"drammatico", "guerra"}, Category: "cinema",
		Year: 2020, Rating: 7.5, IsDir: true,
		ShowID: "show-1", ParentID: "parent-1", ProviderID: "prov",
		SeasonNumber: 2, EpisodeNumber: 3,
		DirectStream: "https://img.test/d.m3u8", IsExternal: true,
		LogoURL: "https://img.test/l.png", BannerURL: "https://img.test/n.jpg",
		Rank: 7, Badge: "NEW",
		Metadata:         flexMap{"mk": "mv"},
		Extra:            flexMap{"ek": "ev"},
		EpisodeNumbering: episodeNumbering(gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE),
	}
	it := &gen.CatalogItem{}
	if err := proto.Unmarshal(seriesCard(lm, "series-9"), it); err != nil {
		t.Fatalf("seriesCard: %v", err)
	}
	if it.Id != "series-9" || it.MediaType != "series" || !it.IsDir {
		t.Errorf("identity = %+v; want series-9 as a series dir", it)
	}
	if it.SeasonNumber != 0 || it.EpisodeNumber != 0 || it.ShowId != "" || it.ParentId != "" {
		t.Errorf("episode fields leaked onto the card: %+v", it)
	}
	if it.Rank != 0 || it.Badge != "" {
		t.Errorf("rank/badge kept: %+v", it)
	}
	if it.Title != "Film" || it.PosterUrl != "https://img.test/p.jpg" || it.Year != 2020 || it.Rating != 7.5 ||
		it.LogoUrl != "https://img.test/l.png" || it.BannerUrl != "https://img.test/n.jpg" ||
		it.ProviderId != "prov" || it.DirectStreamUrl != "https://img.test/d.m3u8" || !it.IsExternal {
		t.Errorf("card content = %+v", it)
	}
	if it.Extra["mk"] != "mv" || it.Extra["ek"] != "ev" || it.Extra["category"] != "cinema" ||
		it.Extra["fanart_url"] != "https://img.test/b.jpg" || it.Extra["plot"] != "Trama" ||
		it.Extra["genres"] != "drammatico,guerra" {
		t.Errorf("extra = %v", it.Extra)
	}
	if it.EpisodeNumbering != gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE {
		t.Errorf("numbering = %v; want ABSOLUTE", it.EpisodeNumbering)
	}

	// Empty details: the card is still a valid series row.
	empty := &gen.CatalogItem{}
	if err := proto.Unmarshal(seriesCard(luaMeta{}, "series-0"), empty); err != nil {
		t.Fatalf("empty seriesCard: %v", err)
	}
	if empty.Id != "series-0" || empty.MediaType != "series" || !empty.IsDir ||
		empty.Title != "" || len(empty.Extra) != 0 {
		t.Errorf("empty card = %+v", empty)
	}
}

// TestCheckSeries covers one check of one series: the plugin gates, the
// latest episode stored (and the card with it), and the plugin saying
// nothing (nil or junk): the check counts, the stored episode stays.
func TestCheckSeries(t *testing.T) {
	db := setupNewEpisodesDB(t)
	now := time.Now()
	day := int64(24 * 3600)
	seed := func(series string, s, e int, foundDaysAgo int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
			air_date, found_at, checked_at) VALUES(?,?,?,?,?,?,?)`,
			"t.newep", series, s, e, "2026-01-01", now.Unix()-foundDaysAgo*day, now.Add(-25*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	getLatest := func(series string) managers.SeriesLatest {
		t.Helper()
		m, err := managers.DB.AllSeriesLatest()
		if err != nil {
			t.Fatal(err)
		}
		return m[[2]string{"t.newep", series}]
	}
	loadDetailsPlugin(t, "t.newep")
	ctx := context.Background()

	// A plugin that isn't loaded is skipped: nothing stored.
	if checkSeries(ctx, "t.unknown", "s-none") {
		t.Error("unknown plugin reported as newer")
	}
	if m, _ := managers.DB.AllSeriesLatest(); len(m) != 0 {
		t.Errorf("unknown plugin stored something: %v", m)
	}

	// A stored S1E3 overtaken by the plugin's S2E5: newer, card stored.
	seed("s1", 1, 3, 3)
	t0 := time.Now()
	if !checkSeries(ctx, "t.newep", "s1") {
		t.Fatal("S2E5 over S1E3 is not newer")
	}
	l := getLatest("s1")
	if l.Season != 2 || l.Episode != 5 || l.AirDate != "2026-12-01" {
		t.Errorf("stored latest = %+v; want S2E5 of 2026-12-01", l)
	}
	if l.FoundAt < t0.Unix() || l.FoundAt > time.Now().Unix() || l.CheckedAt < t0.Unix() {
		t.Errorf("found/checked = %d/%d, want around now", l.FoundAt, l.CheckedAt)
	}
	it := &gen.CatalogItem{}
	if err := proto.Unmarshal(l.Card, it); err != nil {
		t.Fatalf("stored card: %v", err)
	}
	if it.Id != "s1" || it.MediaType != "series" || it.Title != "La serie di test" ||
		it.EpisodeNumbering != gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE ||
		it.Extra["plot"] != "Trama di prova" {
		t.Errorf("card = %+v", it)
	}

	// The plugin says nothing (nil) for "silent": the check counts, the episode stays.
	seed("silent", 1, 3, 3)
	t0 = time.Now()
	if checkSeries(ctx, "t.newep", "silent") {
		t.Error("a silent plugin reported as newer")
	}
	l = getLatest("silent")
	if l.Season != 1 || l.Episode != 3 || l.FoundAt != now.Unix()-3*day || l.CheckedAt < t0.Unix() || len(l.Card) != 0 {
		t.Errorf("silent check = %+v; want S1E3 kept, check time moved, no card", l)
	}

	// Junk the plugin answers for "junk" (not a JSON object): same, on a fresh row.
	t0 = time.Now()
	if checkSeries(ctx, "t.newep", "junk") {
		t.Error("a junk answer reported as newer")
	}
	l = getLatest("junk")
	if l.Season != 0 || l.Episode != 0 || l.FoundAt != 0 || l.CheckedAt < t0.Unix() {
		t.Errorf("junk check = %+v; want an empty latest, check time moved", l)
	}
}

// TestCheckFollowedSeries_NoDB: without a database the checker just returns.
func TestCheckFollowedSeries_NoDB(t *testing.T) {
	prev := managers.DB
	managers.DB = nil
	t.Cleanup(func() { managers.DB = prev })
	checkFollowedSeries(context.Background())
}

// TestCheckFollowedSeries_CancelledContext: the context is checked before
// each series, so a cancelled check asks nothing and stores nothing.
func TestCheckFollowedSeries_CancelledContext(t *testing.T) {
	setupNewEpisodesDB(t)
	loadDetailsPlugin(t, "t.newep.cancel")
	if err := managers.DB.AddToMyList("a", managers.MyListEntry{
		PluginID: "t.newep.cancel", MediaID: "s-cancel", MediaType: "series", Title: "In lista",
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	checkFollowedSeries(ctx)
	if m, err := managers.DB.AllSeriesLatest(); err != nil || len(m) != 0 {
		t.Errorf("cancelled check still ran: %v, %v", m, err)
	}
}

// TestCheckFollowedSeries_ChecksDue runs the whole loop over one due series
// (the checker pauses one second between series, nothing else is slow): the
// plugin is asked, the latest episode and its card are stored, and the new
// episode shows up for the follower.
func TestCheckFollowedSeries_ChecksDue(t *testing.T) {
	db := setupNewEpisodesDB(t)
	now := time.Now()
	loadDetailsPlugin(t, "t.newep.due")
	if err := managers.DB.AddToMyList("a", managers.MyListEntry{
		PluginID: "t.newep.due", MediaID: "s1", MediaType: "series", Title: "In lista",
	}); err != nil {
		t.Fatal(err)
	}
	// Added 100s ago: anything found from now on is newer than "since".
	if _, err := db.Exec(`UPDATE my_list SET added_at = ?`, now.Add(-100*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	// Due: checked 25h ago (the recheck window is 20h), card never fetched.
	if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
		air_date, found_at, checked_at) VALUES(?,?,?,?,?,?,?)`,
		"t.newep.due", "s1", 1, 3, "2026-01-01", now.Add(-3*24*time.Hour).Unix(), now.Add(-25*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	checkFollowedSeries(context.Background())
	t1 := time.Now()

	m, err := managers.DB.AllSeriesLatest()
	if err != nil {
		t.Fatal(err)
	}
	l := m[[2]string{"t.newep.due", "s1"}]
	if l.Season != 2 || l.Episode != 5 || l.AirDate != "2026-12-01" {
		t.Errorf("stored latest = %+v; want S2E5 of 2026-12-01", l)
	}
	if l.FoundAt < t0.Unix() || l.FoundAt > t1.Unix() || l.CheckedAt < t0.Unix() {
		t.Errorf("found/checked = %d/%d, want within [%d, %d]", l.FoundAt, l.CheckedAt, t0.Unix(), t1.Unix())
	}
	if len(l.Card) == 0 {
		t.Error("no card stored for the checked series")
	}

	items, err := newEpisodesFor("a", time.Now())
	if err != nil || len(items) != 1 {
		t.Fatalf("newEpisodesFor = %v, %v; want the one checked series", items, err)
	}
	ne := items[0]
	if ne.PluginId != "t.newep.due" || ne.SeriesId != "s1" || ne.SeasonNumber != 2 || ne.EpisodeNumber != 5 ||
		ne.Title != "In lista" || ne.Item == nil || ne.Item.Badge != BadgeNewEpisode ||
		ne.EpisodeNumbering != gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE {
		t.Errorf("new episode = %+v", ne)
	}
}

// TestNewEpisodeSet: the badge set is the keys of newEpisodesFor; a broken
// database just means no badges, never a panic.
func TestNewEpisodeSet(t *testing.T) {
	db := setupNewEpisodesDB(t)
	now := time.Now()
	day := int64(24 * 3600)
	if _, err := db.Exec(`INSERT INTO watch_history(client_id, provider_id, playable_id, parent_id, navigation_context,
		title, poster, progress_time, total_time, is_completed, season_number, episode_number, last_updated)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?, datetime(?, 'unixepoch'))`,
		"a", "p", "s1_ep", "s1", "Serie s1", "Titolo", "poster", 90, 100, 1, 1, 3, now.Unix()-5*day); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
		air_date, found_at, checked_at) VALUES(?,?,?,?,?,?,?)`,
		"p", "s1", 1, 5, "2026-12-01", now.Unix()-2*day, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if set := newEpisodeSet("a", nil, false); len(set) != 1 || !set[[2]string{"p", "s1"}] {
		t.Errorf("newEpisodeSet(a) = %v; want only p/s1", set)
	}
	if other := newEpisodeSet("b", nil, false); len(other) != 0 {
		t.Errorf("newEpisodeSet(b) = %v; want empty", other)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if broken := newEpisodeSet("a", nil, false); len(broken) != 0 {
		t.Errorf("newEpisodeSet on a closed DB = %v; want empty", broken)
	}
}

// TestGetNewEpisodes_DBError: a failing database reads as an internal error.
func TestGetNewEpisodes_DBError(t *testing.T) {
	db := setupNewEpisodesDB(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxKeyDeviceID{}, "a")
	h := &MediaHandler{}
	_, err := h.GetNewEpisodes(ctx, &gen.NewEpisodesRequest{})
	if status.Code(err) != codes.Internal {
		t.Errorf("GetNewEpisodes on a broken DB = %v; want Internal", err)
	}
}

// TestNewEpisodesFor_Boundaries: the window edge (found_at exactly 14 days
// old is still news), the "since" edge (found the same second it was watched
// is not), season comparison across seasons, and an unreadable card.
func TestNewEpisodesFor_Boundaries(t *testing.T) {
	db := setupNewEpisodesDB(t)
	now := time.Now()
	watched := func(series string, s, e int, lastUpdated int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO watch_history(client_id, provider_id, playable_id, parent_id, navigation_context,
			title, poster, progress_time, total_time, is_completed, season_number, episode_number, last_updated)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?, datetime(?, 'unixepoch'))`,
			"a", "p", series+"_ep", series, "S "+series, "t", "p", 90, 100, 1, s, e, lastUpdated); err != nil {
			t.Fatal(err)
		}
	}
	latest := func(series string, s, e int, found int64, card []byte) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
			air_date, found_at, checked_at, card) VALUES(?,?,?,?,?,?,?,?)`,
			"p", series, s, e, "2026-12-01", found, found, card); err != nil {
			t.Fatal(err)
		}
	}

	cutoff := now.Add(-newEpisodeWindow).Unix()
	weeks := func(days int) int64 { return now.AddDate(0, 0, -days).Unix() }
	watched("edge-cutoff", 1, 1, weeks(20))
	latest("edge-cutoff", 1, 5, cutoff, nil) // found exactly at the window edge: news
	watched("edge-old", 1, 1, weeks(20))
	latest("edge-old", 1, 5, cutoff-1, nil) // one second out: not news

	since := weeks(5)
	watched("edge-since", 1, 3, since)
	latest("edge-since", 1, 5, since, nil) // seen the second it was watched: not news
	watched("edge-since-plus", 1, 3, since)
	latest("edge-since-plus", 1, 5, since+1, nil) // one second later: news

	watched("lower-season", 2, 1, weeks(5))
	latest("lower-season", 1, 9, weeks(2), nil) // an older season out: not news
	watched("higher-season", 1, 5, weeks(5))
	latest("higher-season", 2, 1, weeks(2), nil) // a newer season out: news

	watched("bad-card", 1, 1, weeks(5))
	latest("bad-card", 1, 5, weeks(2), []byte{0xFF, 0xFF, 0xFF, 0xFF}) // unreadable card: still news, no card

	items, err := newEpisodesFor("a", now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*gen.NewEpisode{}
	for _, it := range items {
		got[it.SeriesId] = it
	}
	for _, s := range []string{"edge-cutoff", "edge-since-plus", "higher-season", "bad-card"} {
		if got[s] == nil {
			t.Errorf("%s missing from the new episodes", s)
		}
	}
	if len(got) != 4 {
		t.Errorf("new episodes = %v; want exactly the four above", got)
	}
	if it := got["higher-season"]; it != nil && (it.SeasonNumber != 2 || it.EpisodeNumber != 1) {
		t.Errorf("higher-season = %+v; want S2E1", it)
	}
	if it := got["bad-card"]; it != nil && it.Item != nil {
		t.Errorf("bad-card = %+v; want the episode without a card", it)
	}
}
