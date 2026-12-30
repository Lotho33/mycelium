package pileus

import (
	"context"
	"encoding/json"
	"log"
	"sort"
	"sync"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"mycelium/internal/core"
	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// New episodes of followed series. Once a day each series some profile
// follows (in a list as a series, or watched lately) has its details asked
// to its plugin, in the background and one at a time; the latest episode the
// plugin reports (SeriesDetails.latest_episode) goes to series_latest with
// the time the server first saw it. Nothing here knows any site: a plugin
// that doesn't report latest_episode simply never flags anything.
//
// A profile gets "new_episode" on a series when that episode came out after
// it last watched the series (or added it, if never watched), is past where
// it got to, and was seen in the last newEpisodeWindow.

const (
	newEpisodeWindow   = 14 * 24 * time.Hour
	newEpisodeRecheck  = 20 * time.Hour // a series is checked at most this often
	newEpisodeTick     = time.Hour      // how often the checker looks for due series
	newEpisodeFirstRun = 10 * time.Minute
	newEpisodeActive   = 90 // days: a series watched since then counts as followed
	newEpisodePerTick  = 200
	newEpisodeCallWait = 5 * time.Second // for a free Lua state; never queues behind clients
	newEpisodeTimeout  = 60 * time.Second
	BadgeNewEpisode    = "new_episode"
)

var newEpisodeOnce sync.Once

// startNewEpisodeChecker starts the background check (once per process).
func startNewEpisodeChecker() {
	newEpisodeOnce.Do(func() {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[new-episodes] PANIC recuperato: %v", r)
				}
			}()
			time.Sleep(newEpisodeFirstRun)
			for {
				checkFollowedSeries(context.Background())
				time.Sleep(newEpisodeTick)
			}
		}()
	})
}

// checkFollowedSeries checks the followed series not checked lately.
func checkFollowedSeries(ctx context.Context) {
	if managers.DB == nil {
		return
	}
	due, err := managers.DB.FollowedSeries(newEpisodeActive, time.Now().Add(-newEpisodeRecheck).Unix())
	if err != nil {
		log.Printf("[new-episodes] serie seguite: %v", err)
		return
	}
	// A series whose plugin isn't running can't be asked, and it stays due for
	// the next tick: leaving it in the list would let newEpisodePerTick of them
	// take the whole tick, since it is ordered by recent activity and not by
	// when the series was last checked, and the healthy ones behind it would
	// never be asked.
	askable := due[:0]
	for _, k := range due {
		if engine.LuaPlugins.Has(k[0]) && engine.LuaPlugins.IsOperational(k[0]) {
			askable = append(askable, k)
		}
	}
	due = askable
	if len(due) > newEpisodePerTick {
		due = due[:newEpisodePerTick]
	}
	pause := time.Second
	if core.LowEnd() {
		pause = 3 * time.Second
	}
	found := 0
	for _, k := range due {
		if ctx.Err() != nil {
			return
		}
		if checkSeries(ctx, k[0], k[1]) {
			found++
		}
		time.Sleep(pause)
	}
	if len(due) > 0 {
		log.Printf("[new-episodes] %d serie controllate, %d con un episodio nuovo", len(due), found)
	}
}

// checkSeries asks pluginID for seriesID's latest episode and stores it,
// with the series' card; true when it is a newer one than stored. A plugin
// that isn't running is skipped (checked again next tick); any other
// failure counts as a check.
func checkSeries(ctx context.Context, pluginID, seriesID string) bool {
	if !engine.LuaPlugins.Has(pluginID) || !engine.LuaPlugins.IsOperational(pluginID) {
		return false
	}
	le, card := fetchLatestEpisode(ctx, pluginID, seriesID)
	var s, e int32
	var air string
	if le != nil {
		s, e, air = le.SeasonNumber, le.EpisodeNumber, le.AirDate
	}
	newer, err := managers.DB.SetSeriesLatest(pluginID, seriesID, s, e, air)
	if err == nil {
		err = managers.DB.SetSeriesCard(pluginID, seriesID, card)
	}
	if err != nil {
		log.Printf("[new-episodes] %s/%s: %v", pluginID, seriesID, err)
	}
	return newer
}

// fetchLatestEpisode: the plugin's details of a series, background class:
// its latest episode and its card (marshalled CatalogItem, nil on failure).
func fetchLatestEpisode(ctx context.Context, pluginID, seriesID string) (*gen.LatestEpisode, []byte) {
	cctx, cancel := context.WithTimeout(ctx, newEpisodeTimeout)
	defer cancel()
	b, err := engine.LuaPlugins.CallEntrypointJSONBackgroundCtx(cctx, pluginID, engine.EPGetDetails,
		map[string]any{"media_id": seriesID}, "", nil, newEpisodeCallWait)
	if err != nil || isNullJSON(b) {
		return nil, nil
	}
	var lm luaMeta
	if json.Unmarshal(b, &lm) != nil {
		return nil, nil
	}
	return lm.LatestEpisode.proto(lm.seriesNumbering()), seriesCard(lm, seriesID)
}

// seriesCard: the card of a series from its details, for the "new episode"
// row. The details' own episode/season fields don't belong on a series card.
func seriesCard(lm luaMeta, seriesID string) []byte {
	it := luaMetaToCatalogItem(lm)
	it.Id, it.MediaType, it.IsDir = seriesID, "series", true
	it.SeasonNumber, it.EpisodeNumber, it.ShowId, it.ParentId = 0, 0, "", ""
	it.Rank, it.Badge = 0, ""
	b, err := proto.Marshal(it)
	if err != nil {
		return nil
	}
	return b
}

// follow is what a profile's own records say about a series it follows: since
// when a new episode counts as news for it, and where it got to.
type follow struct {
	since         int64
	season, ep    int32
	title, poster string
}

// seriesFollows: the series owner follows — in a list as a series, or watched
// lately — and where each one got to. list is the owner's whole list; pass nil
// to read it, or the rows a caller already read (GetMyList reads them anyway).
func seriesFollows(owner string, list []managers.MyListEntry) (map[[2]string]follow, error) {
	if list == nil {
		var err error
		list, err = managers.DB.GetMyList(owner, "")
		if err != nil {
			return nil, err
		}
	}
	watched, err := managers.DB.SeriesWatchState(owner)
	if err != nil {
		return nil, err
	}
	follows := map[[2]string]follow{}
	for _, e := range list {
		if e.MediaType == "series" {
			follows[[2]string{e.PluginID, e.MediaID}] = follow{since: e.AddedAt, title: e.Title, poster: e.PosterURL}
		}
	}
	for k, w := range watched {
		f := follows[k]
		// Watched: news is what came after the last time it was watched.
		f.since, f.season, f.ep = w.LastWatched, w.Season, w.Episode
		if f.title == "" {
			f.title = w.Title
		}
		if f.poster == "" {
			f.poster = w.Poster
		}
		follows[k] = f
	}
	return follows, nil
}

// newEpisodeMatch: a followed series with an episode new to the owner — what
// it got to, and what its plugin reported.
type newEpisodeMatch struct {
	key [2]string
	f   follow
	l   managers.SeriesLatest
}

// newEpisodeMatches: the followed series with an episode new to the owner (see
// the file comment), most recent first.
func newEpisodeMatches(follows map[[2]string]follow, latest map[[2]string]managers.SeriesLatest, now time.Time) []newEpisodeMatch {
	cutoff := now.Add(-newEpisodeWindow).Unix()
	var out []newEpisodeMatch
	for k, f := range follows {
		l, ok := latest[k]
		if !ok || l.FoundAt == 0 || l.FoundAt < cutoff || l.FoundAt <= f.since {
			continue
		}
		if !managers.EpisodeAfter(l.Season, l.Episode, f.season, f.ep) {
			continue
		}
		out = append(out, newEpisodeMatch{key: k, f: f, l: l})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].l.FoundAt > out[j].l.FoundAt })
	return out
}

// newEpisodesFor lists owner's series with a new episode (see the file
// comment), most recent first. This is the one answer that needs the cards:
// the badge check doesn't (see newEpisodeSet).
func newEpisodesFor(owner string, now time.Time) ([]*gen.NewEpisode, error) {
	// Nothing older than the window can be news, so the rows outside it are not
	// read at all (SeriesLatestSince reads no card column). The cards themselves
	// are asked for by key afterwards: the library can hold far more series than
	// an answer has new episodes.
	latest, err := managers.DB.SeriesLatestSince(now.Add(-newEpisodeWindow).Unix())
	if err != nil || len(latest) == 0 {
		return nil, err
	}
	follows, err := seriesFollows(owner, nil)
	if err != nil {
		return nil, err
	}
	matches := newEpisodeMatches(follows, latest, now)
	keys := make([][2]string, 0, len(matches))
	for _, m := range matches {
		keys = append(keys, m.key)
	}
	cards, err := managers.DB.SeriesLatestCards(keys)
	if err != nil {
		return nil, err
	}
	var out []*gen.NewEpisode
	for _, m := range matches {
		ne := &gen.NewEpisode{
			PluginId: m.key[0], SeriesId: m.key[1], Title: m.f.title, PosterUrl: m.f.poster,
			SeasonNumber: m.l.Season, EpisodeNumber: m.l.Episode, AirDate: m.l.AirDate, FoundAt: m.l.FoundAt,
		}
		if card := cards[m.key]; len(card) > 0 {
			it := &gen.CatalogItem{}
			if proto.Unmarshal(card, it) == nil {
				it.Id, it.Badge = m.key[1], BadgeNewEpisode
				if it.Title == "" {
					it.Title = m.f.title
				}
				if it.PosterUrl == "" {
					it.PosterUrl = m.f.poster
				}
				ne.Item = it
				// The card keeps the series' numbering from the same check.
				ne.EpisodeNumbering = it.EpisodeNumbering
			}
		}
		out = append(out, ne)
	}
	return out, nil
}

// newEpisodeSet: the keys of newEpisodesFor, for badging lists. Errors just
// mean no badges. A badge is a key, not a card: only the latest episodes found
// in the window are asked for (SeriesLatestSince reads no card column), and a
// list the caller already read whole is used instead of read again.
func newEpisodeSet(owner string, list []managers.MyListEntry, whole bool) map[[2]string]bool {
	if !whole {
		list = nil // a list filtered by plugin is not the owner's whole list
	}
	now := time.Now()
	follows, err := seriesFollows(owner, list)
	if err != nil {
		log.Printf("[new-episodes] %v", err)
		return map[[2]string]bool{}
	}
	latest, err := managers.DB.SeriesLatestSince(now.Add(-newEpisodeWindow).Unix())
	if err != nil {
		log.Printf("[new-episodes] %v", err)
		return map[[2]string]bool{}
	}
	set := make(map[[2]string]bool, len(latest))
	for _, m := range newEpisodeMatches(follows, latest, now) {
		set[m.key] = true
	}
	return set
}

func (h *MediaHandler) GetNewEpisodes(ctx context.Context, _ *gen.NewEpisodesRequest) (*gen.NewEpisodesResponse, error) {
	owner, err := myListOwner(ctx)
	if err != nil {
		return nil, err
	}
	items, err := newEpisodesFor(owner, time.Now())
	if err != nil {
		log.Printf("[pileus/media] GetNewEpisodes: %v", err)
		return nil, status.Error(codes.Internal, "lettura dei nuovi episodi non riuscita")
	}
	return &gen.NewEpisodesResponse{Items: items}, nil
}
