package pileus

import (
	"encoding/json"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/protobuf/proto"
)

func decodeMeta(t *testing.T, js string) luaMeta {
	t.Helper()
	var lm luaMeta
	if err := json.Unmarshal([]byte(js), &lm); err != nil {
		t.Fatalf("decode %s: %v", js, err)
	}
	return lm
}

func TestCardRankAndBadge(t *testing.T) {
	cases := []struct {
		js    string
		rank  int32
		badge string
	}{
		{`{"id":"a","rank":3,"badge":"new"}`, 3, "new"},
		{`{"id":"a","rank":"7","badge":" New_Episode "}`, 7, "new_episode"},
		{`{"id":"a","rank":2.0}`, 2, ""},
		{`{"id":"a","rank":-4}`, 0, ""},
		{`{"id":"a","rank":{"x":1},"badge":"un testo troppo lungo per essere un badge"}`, 0, ""},
		{`{"id":"a"}`, 0, ""},
	}
	for _, c := range cases {
		it := luaMetaToCatalogItem(decodeMeta(t, c.js))
		if it.Rank != c.rank || it.Badge != c.badge {
			t.Errorf("%s: rank %d badge %q, want %d %q", c.js, it.Rank, it.Badge, c.rank, c.badge)
		}
	}
}

func TestSeriesLatestEpisode(t *testing.T) {
	series := func(js string) *gen.SeriesDetails {
		resp := &gen.DetailsResponse{}
		populateDetails(resp, decodeMeta(t, js))
		return resp.GetSeries()
	}
	sd := series(`{"id":"s","media_type":"series","latest_episode":{"season_number":2,"episode_number":8,"air_date":"2026-11-20"}}`)
	if le := sd.GetLatestEpisode(); le == nil || le.SeasonNumber != 2 || le.EpisodeNumber != 8 || le.AirDate != "2026-11-20" {
		t.Errorf("latest episode = %v", le)
	}
	// An empty Lua table serialises as []: no latest episode, no failure.
	for _, js := range []string{
		`{"id":"s","media_type":"series","latest_episode":[]}`,
		`{"id":"s","media_type":"series","latest_episode":{"season_number":1}}`,
		`{"id":"s","media_type":"series"}`,
	} {
		if le := series(js).GetLatestEpisode(); le != nil {
			t.Errorf("%s: latest episode = %v, want none", js, le)
		}
	}
}

func TestEpisodeNumbering(t *testing.T) {
	const (
		unspec   = gen.EpisodeNumbering_EPISODE_NUMBERING_UNSPECIFIED
		seasonal = gen.EpisodeNumbering_EPISODE_NUMBERING_SEASONAL
		absolute = gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE
	)
	details := func(js string) *gen.SeriesDetails {
		resp := &gen.DetailsResponse{}
		populateDetails(resp, decodeMeta(t, js))
		return resp.GetSeries()
	}

	// Absolute numbering, seasons paged as episode ranges.
	sd := details(`{"id":"s","media_type":"series","episode_numbering":"absolute",
		"latest_episode":{"season_number":12,"episode_number":1155},
		"seasons":[
			{"number":1,"label":"Ep. 1–100","directory_id":"d1","kind":"episode_range","first_episode":1,"last_episode":100},
			{"number":12,"label":"Ep. 1101–1155","directory_id":"d12","kind":"episode_range","first_episode":"1101","last_episode":1155.0}]}`)
	if sd.EpisodeNumbering != absolute || sd.GetLatestEpisode().GetEpisodeNumbering() != absolute {
		t.Errorf("numbering = %v, latest %v; want ABSOLUTE", sd.EpisodeNumbering, sd.GetLatestEpisode())
	}
	if len(sd.Seasons) != 2 {
		t.Fatalf("seasons = %v", sd.Seasons)
	}
	for i, want := range [][3]int32{{1, 1, 100}, {12, 1101, 1155}} {
		s := sd.Seasons[i]
		if s.Kind != gen.SeasonKind_SEASON_KIND_EPISODE_RANGE || s.Number != want[0] ||
			s.FirstEpisode != want[1] || s.LastEpisode != want[2] {
			t.Errorf("season %d = %v, want range %v", i, s, want)
		}
	}

	// Real seasons: kind left at SEASON, first/last ignored even if sent.
	sd = details(`{"id":"s","media_type":"series","episode_numbering":"seasonal",
		"seasons":[{"number":1,"directory_id":"d1","kind":"season","first_episode":1,"last_episode":10}]}`)
	if sd.EpisodeNumbering != seasonal || sd.Seasons[0].Kind != gen.SeasonKind_SEASON_KIND_SEASON ||
		sd.Seasons[0].FirstEpisode != 0 || sd.Seasons[0].LastEpisode != 0 {
		t.Errorf("seasonal = %v %v", sd.EpisodeNumbering, sd.Seasons[0])
	}

	// Nothing said: UNSPECIFIED (today's behaviour). Unknown values and
	// shapes never fail the decode.
	for _, js := range []string{
		`{"id":"s","media_type":"series","seasons":[{"number":1,"directory_id":"d1"}]}`,
		`{"id":"s","media_type":"series","episode_numbering":"weekly"}`,
		`{"id":"s","media_type":"series","episode_numbering":[],"seasons":[{"number":1,"directory_id":"d1","kind":{}}]}`,
	} {
		if sd := details(js); sd.EpisodeNumbering != unspec {
			t.Errorf("%s: numbering = %v, want UNSPECIFIED", js, sd.EpisodeNumbering)
		}
	}
	// Episode ranges without episode_numbering imply ABSOLUTE.
	if sd := details(`{"id":"s","media_type":"series","seasons":[{"number":1,"directory_id":"d1","kind":"episode_range"}]}`); sd.EpisodeNumbering != absolute {
		t.Errorf("range without numbering = %v, want ABSOLUTE", sd.EpisodeNumbering)
	}

	// Cards, episodes of a season, episode details.
	if it := luaMetaToCatalogItem(decodeMeta(t, `{"id":"e","media_type":"episode","episode_numbering":"Absolute","season_number":4,"episode_number":350}`)); it.EpisodeNumbering != absolute {
		t.Errorf("card numbering = %v", it.EpisodeNumbering)
	}
	if it := luaMetaToCatalogItem(decodeMeta(t, `{"id":"e","episode_numbering":1}`)); it.EpisodeNumbering != seasonal {
		t.Errorf("numeric numbering = %v", it.EpisodeNumbering)
	}
	if ep := luaMetaToEpisodeInfo(decodeMeta(t, `{"id":"e","episode_numbering":"absolute","episode_number":350}`)); ep.EpisodeNumbering != absolute {
		t.Errorf("episode info numbering = %v", ep.EpisodeNumbering)
	}
	resp := &gen.DetailsResponse{}
	populateDetails(resp, decodeMeta(t, `{"id":"e","media_type":"episode","episode_numbering":"absolute"}`))
	if n := resp.GetEpisode().GetEpisodeNumbering(); n != absolute {
		t.Errorf("episode details numbering = %v", n)
	}
	// The series card for "new episodes" keeps the series' numbering.
	card := &gen.CatalogItem{}
	if err := proto.Unmarshal(seriesCard(decodeMeta(t, `{"id":"s","media_type":"series","episode_numbering":"absolute"}`), "s"), card); err != nil || card.EpisodeNumbering != absolute {
		t.Errorf("series card numbering = %v (%v)", card.EpisodeNumbering, err)
	}
}
