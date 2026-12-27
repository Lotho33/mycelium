package pileus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/engine"
	"mycelium/pkg/models"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// debugLog controls verbose logging of raw plugin responses.
// Enable with MYCELIUM_DEBUG=1. Off by default to avoid leaking credentials
// that plugins may embed in metadata/headers.
var debugLog = os.Getenv("MYCELIUM_DEBUG") == "1"

// luaPipelineProvider adapts the embedded Lua plugin engine to PipelineProvider.
type luaPipelineProvider struct{ id string }

func (p *luaPipelineProvider) GetCatalog(ctx context.Context, catalogID string, page int) ([]*gen.CatalogItem, bool, error) {
	// The home opens a plugin's catalogs first: have its search filters ready
	// by the time the search screen asks.
	p.warmSearchFilters()
	lms, hasMore, err := luaCallLuaMetasPaged(ctx, p.id, engine.EPGetCatalog, map[string]any{
		"catalog_id": catalogID,
		"page":       page,
	}, profileIDFromCtx(ctx))
	if err != nil {
		return nil, false, err
	}
	return luaMetasToCatalogItems(lms), hasMore, nil
}

// GetSearchFilters serves the plugin's filters from a server-side cache
// (warmed at startup for every plugin, and again by the plugin's first
// catalog request), so opening a search screen doesn't wait on a plugin busy
// with the home's catalogs and details: a plugin has a single LState for all
// user-facing calls, and right after a plugin switch that state is taken by
// the home's hero/details — a cold filters call used to time out there and
// the filters only showed up on the second visit. Once known, filters are
// served even past their TTL (refreshed in the background): genre lists
// barely change, and a stale list beats a dead Filters button. A plugin that
// declares filters but can't produce any yet answers UNAVAILABLE — never an
// empty list, which reads as "no filters".
func (p *luaPipelineProvider) GetSearchFilters(ctx context.Context) ([]*gen.SearchFilter, error) {
	loaded, declared, version := engine.LuaPlugins.EntrypointInfo(p.id, engine.EPGetSearchFilters)
	if !loaded || !declared {
		return nil, nil
	}
	e, ok := searchFiltersEntryFor(p.id)
	if ok && e.version == version {
		if time.Since(e.at) > searchFiltersTTL {
			p.warmSearchFilters()
		}
		return e.filters, nil
	}
	f, err := loadSearchFilters(ctx, p.id, version)
	if err != nil {
		if ok {
			// The previous plugin version's filters beat none at all.
			return e.filters, nil
		}
		return nil, status.Error(codes.Unavailable, "filtri di ricerca non disponibili, riprova")
	}
	return f, nil
}

// warmSearchFilters fills the filters cache in the background, once per
// plugin version.
func (p *luaPipelineProvider) warmSearchFilters() {
	loaded, declared, version := engine.LuaPlugins.EntrypointInfo(p.id, engine.EPGetSearchFilters)
	if !loaded || !declared {
		return
	}
	if _, ok := searchFiltersCached(p.id, version); ok {
		return
	}
	go func() { _, _ = loadSearchFilters(context.Background(), p.id, version) }()
}

// WarmAllSearchFilters fills the filters cache of every operational plugin
// in the background — at startup, before any client is browsing, so the
// first GetSearchFilters is a cache hit instead of a call competing with the
// home's burst for the plugin's one interactive LState.
func WarmAllSearchFilters() {
	for _, mf := range engine.LuaPlugins.GetMeta() {
		if engine.LuaPlugins.IsOperational(mf.ID) {
			(&luaPipelineProvider{id: mf.ID}).warmSearchFilters()
		}
	}
}

type searchFiltersEntry struct {
	version string
	filters []*gen.SearchFilter
	at      time.Time
}

// searchFiltersCall is one plugin call in flight, shared by concurrent
// callers.
type searchFiltersCall struct {
	done    chan struct{}
	filters []*gen.SearchFilter
	err     error
}

var (
	searchFiltersMu       sync.Mutex
	searchFiltersCache    = map[string]searchFiltersEntry{}
	searchFiltersInFlight = map[string]*searchFiltersCall{}
)

// searchFiltersTTL bounds how stale a plugin's filters may get (genre lists
// change rarely; a plugin update changes the version and the key).
const searchFiltersTTL = 6 * time.Hour

// searchFiltersCached returns id's filters only when fresh: same plugin
// version, within the TTL.
func searchFiltersCached(id, version string) ([]*gen.SearchFilter, bool) {
	e, ok := searchFiltersEntryFor(id)
	if !ok || e.version != version || time.Since(e.at) > searchFiltersTTL {
		return nil, false
	}
	return e.filters, true
}

// searchFiltersEntryFor returns the last filters obtained for id, of any
// version or age.
func searchFiltersEntryFor(id string) (searchFiltersEntry, bool) {
	searchFiltersMu.Lock()
	defer searchFiltersMu.Unlock()
	e, ok := searchFiltersCache[id]
	return e, ok
}

// loadSearchFilters calls the plugin (one call at a time per plugin) and
// caches a non-empty result.
func loadSearchFilters(ctx context.Context, id, version string) ([]*gen.SearchFilter, error) {
	key := id + "@" + version
	searchFiltersMu.Lock()
	c, ok := searchFiltersInFlight[key]
	if !ok {
		// The call outlives the caller that started it: others may be waiting,
		// and its result fills the cache either way.
		c = &searchFiltersCall{done: make(chan struct{})}
		searchFiltersInFlight[key] = c
		go func() {
			callCtx, cancel := context.WithTimeout(context.Background(), searchFiltersCallTimeout)
			defer cancel()
			c.filters, c.err = callSearchFilters(callCtx, id)
			searchFiltersMu.Lock()
			delete(searchFiltersInFlight, key)
			if c.err == nil && len(c.filters) > 0 {
				searchFiltersCache[id] = searchFiltersEntry{version: version, filters: c.filters, at: time.Now()}
			}
			searchFiltersMu.Unlock()
			close(c.done)
		}()
	}
	searchFiltersMu.Unlock()
	select {
	case <-c.done:
		return c.filters, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// searchFiltersCallTimeout bounds one plugin call for the filters.
const searchFiltersCallTimeout = 20 * time.Second

func callSearchFilters(ctx context.Context, id string) ([]*gen.SearchFilter, error) {
	b, err := engine.LuaPlugins.CallEntrypointJSONCtx(ctx, id, engine.EPGetSearchFilters, map[string]any{}, "")
	if err != nil {
		log.Printf("[pileus/search] %s get_search_filters: %v", id, err)
		return nil, err
	}
	if isNullJSON(b) {
		return nil, nil
	}
	var defs []luaFilterDef
	if err := json.Unmarshal(b, &defs); err != nil {
		log.Printf("[pileus/search] %s get_search_filters: unexpected shape: %v", id, err)
		return nil, err
	}
	filters := make([]*gen.SearchFilter, 0, len(defs))
	for _, d := range defs {
		f := &gen.SearchFilter{Id: d.ID, Label: d.Label, Type: d.Type}
		for _, o := range d.Options {
			f.Options = append(f.Options, &gen.FilterOption{Id: o.ID, Label: o.Label})
		}
		filters = append(filters, f)
	}
	return filters, nil
}

func (p *luaPipelineProvider) Search(ctx context.Context, query string, page int, filters map[string]string) ([]*gen.CatalogItem, bool, error) {
	filtersAny := make(map[string]any, len(filters))
	for k, v := range filters {
		filtersAny[k] = v
	}
	if debugLog {
		log.Printf("[pileus/search] plugin=%s query=%q page=%d filters=%v", p.id, query, page, filters)
	}
	b, err := engine.LuaPlugins.CallEntrypointJSONCtx(ctx, p.id, engine.EPSearch, map[string]any{
		"query":   query,
		"page":    page,
		"filters": filtersAny,
	}, profileIDFromCtx(ctx))
	if err != nil {
		return nil, false, err
	}
	lms, hasMore, err := luaMetasFromJSON(b)
	if err != nil {
		return nil, false, err
	}
	if debugLog {
		if len(b) < 300 {
			log.Printf("[pileus/search] raw=%s hasMore=%v items=%d", string(b), hasMore, len(lms))
		} else {
			log.Printf("[pileus/search] hasMore=%v items=%d raw_prefix=%s", hasMore, len(lms), string(b[:200]))
		}
	}
	return luaMetasToCatalogItems(lms), hasMore, nil
}

func (p *luaPipelineProvider) GetDetails(ctx context.Context, mediaID string) (*gen.DetailsResponse, error) {
	b, err := engine.LuaPlugins.CallEntrypointJSONCtx(ctx, p.id, engine.EPGetDetails, map[string]any{
		"media_id": mediaID,
	}, profileIDFromCtx(ctx))
	if err != nil {
		return nil, err
	}
	if isNullJSON(b) {
		return nil, status.Errorf(codes.NotFound, "item not found: %s", mediaID)
	}
	if debugLog {
		log.Printf("[GetDetails] raw json for %s: %.500s", mediaID, string(b))
	}
	var lm luaMeta
	if err := json.Unmarshal(b, &lm); err != nil {
		return nil, err
	}
	if debugLog {
		log.Printf("[GetDetails] lm.MediaType=%q isDir=%v seasons=%d", lm.MediaType, lm.IsDir, len(lm.Seasons))
	}
	resp := &gen.DetailsResponse{Item: luaMetaToCatalogItem(lm)}
	populateDetails(resp, lm)
	return resp, nil
}

func (p *luaPipelineProvider) Browse(ctx context.Context, dirID string, page int) (*gen.BrowseResponse, error) {
	lms, hasMore, err := luaCallLuaMetasPaged(ctx, p.id, engine.EPBrowse, map[string]any{
		"directory_id": dirID,
		"page":         page,
	}, profileIDFromCtx(ctx))
	if err != nil {
		return nil, err
	}
	resp := &gen.BrowseResponse{HasMore: hasMore}
	for _, lm := range lms {
		if lm.MediaType == models.TypeEpisode {
			resp.Episodes = append(resp.Episodes, luaMetaToEpisodeInfo(lm))
		} else {
			resp.Items = append(resp.Items, luaMetaToCatalogItem(lm))
		}
	}
	return resp, nil
}

func (p *luaPipelineProvider) GetStreams(ctx context.Context, mediaID string) ([]*gen.StreamSource, error) {
	b, err := engine.LuaPlugins.CallEntrypointJSONCtx(ctx, p.id, engine.EPGetStreams, map[string]any{
		"media_id": mediaID,
	}, profileIDFromCtx(ctx))
	if err != nil {
		return nil, err
	}

	type srcEntry struct {
		ID      string `json:"id"`
		Label   string `json:"label"`
		Quality string `json:"quality"`
		IsLive  bool   `json:"is_live"`
		// Lua serialises an empty table as {} or []: both decode to no path.
		Path flexStrings `json:"path"`
	}
	toProto := func(ss []srcEntry) []*gen.StreamSource {
		out := make([]*gen.StreamSource, 0, len(ss))
		for _, s := range ss {
			out = append(out, &gen.StreamSource{Id: s.ID, Label: s.Label, Quality: s.Quality, IsLive: s.IsLive, Path: s.Path})
		}
		return out
	}
	// nil from the plugin means "a single stream: resolve the media id". An
	// explicit list, even empty, is taken as is.
	if isNullJSON(b) {
		return []*gen.StreamSource{{Id: mediaID, Label: "Stream", Quality: "Auto"}}, nil
	}
	var direct []srcEntry
	if json.Unmarshal(b, &direct) == nil {
		return toProto(direct), nil
	}
	var wrapped struct {
		Sources []srcEntry `json:"sources"`
	}
	if err := json.Unmarshal(b, &wrapped); err != nil {
		return nil, fmt.Errorf("get_streams: unexpected result shape: %w", err)
	}
	return toProto(wrapped.Sources), nil
}

func (p *luaPipelineProvider) ResolveStream(ctx context.Context, streamID string, onProgress engine.ProgressFunc) (*ResolvedStream, error) {
	ctx, profileUsed := engine.WithProfileUse(ctx)
	ctx, deviceUsed := engine.WithDeviceUse(ctx)
	b, err := engine.LuaPlugins.CallEntrypointJSONWithProgressCtx(ctx, p.id, engine.EPResolveStream, map[string]any{
		"stream_id": streamID,
	}, profileIDFromCtx(ctx), onProgress)
	if err != nil {
		return nil, err
	}
	rs, err := parseLuaResolved(b)
	if rs != nil {
		rs.PerProfile, rs.PerDevice = profileUsed.Load(), deviceUsed.Load()
	}
	return rs, err
}

// warmResolveAcquireWait is how long a warm waits for a free Lua state
// before giving up: it never queues behind cron tasks.
const warmResolveAcquireWait = 2 * time.Second

// warmResolve is ResolveStream run ahead of Play (WarmStream): background
// class, a short wait for a state, and args.warm = true so the plugin skips
// what only a real Play should do (e.g. remembering the chosen language).
func (p *luaPipelineProvider) warmResolve(ctx context.Context, streamID string, onProgress engine.ProgressFunc) (*ResolvedStream, error) {
	b, err := engine.LuaPlugins.CallEntrypointJSONBackgroundCtx(ctx, p.id, engine.EPResolveStream, map[string]any{
		"stream_id": streamID,
		"warm":      true,
	}, profileIDFromCtx(ctx), onProgress, warmResolveAcquireWait)
	if err != nil {
		return nil, err
	}
	return parseLuaResolved(b)
}

// parseLuaResolved decodes resolve_stream's result.
func parseLuaResolved(b json.RawMessage) (*ResolvedStream, error) {
	if isNullJSON(b) {
		return nil, status.Error(codes.NotFound, "stream not resolved: plugin returned nil")
	}
	var result struct {
		URL string `json:"url"`
		// flexMap: an empty Lua table ({}) serialises as [].
		Headers flexMap `json:"headers"`
		IsLive  bool    `json:"is_live"`
		Extra   flexMap `json:"extra"`
		// An empty Lua table serialises as [] here too, which decodes fine.
		Subtitles []struct {
			URL  string `json:"url"`
			Lang string `json:"lang"`
			Name string `json:"name"`
			// DataBase64: the file itself instead of url (core.PutInlineSubtitle).
			DataBase64 string `json:"data_base64"`
			Default    bool   `json:"default"`
		} `json:"subtitles"`
		// Proxy: through mycelium's proxy even for a direct_stream plugin.
		Proxy bool `json:"proxy"`
	}
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, fmt.Errorf("invalid lua result: %w", err)
	}
	if result.URL == "" {
		return nil, status.Error(codes.NotFound, "stream not resolved: empty URL")
	}
	rs := &ResolvedStream{
		URL:     result.URL,
		Headers: map[string]string(result.Headers),
		IsLive:  result.IsLive,
		Extra:   map[string]string(result.Extra),
		Proxy:   result.Proxy,
	}
	for _, s := range result.Subtitles {
		u := s.URL
		if s.DataBase64 != "" {
			data, err := base64.StdEncoding.DecodeString(s.DataBase64)
			if err != nil {
				log.Printf("[pileus/lua] subtitle %q: data_base64: %v", s.Name, err)
				continue
			}
			var ok bool
			if u, ok = core.PutInlineSubtitle(data); !ok {
				log.Printf("[pileus/lua] subtitle %q: empty or over %d bytes", s.Name, core.MaxInlineSubtitleBytes)
				continue
			}
		}
		rs.Subtitles = append(rs.Subtitles, core.ExtSubtitle{URL: u, Lang: s.Lang, Name: s.Name, Default: s.Default})
	}
	return rs, nil
}

type luaFilterDef struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Type    string `json:"type"`
	Options []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"options"`
}

// ─────────────────────────────────────────────────────────────────────────────
// flexMap tolerates an empty JSON array ("[]") in place of an empty object
// (Lua serialises empty tables as arrays), and number or boolean values
// (turned into strings): one sloppy field must not fail a whole page.
// ─────────────────────────────────────────────────────────────────────────────

type flexMap map[string]string

func (m *flexMap) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '[' {
		*m = nil
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(flexMap, len(raw))
	for k, v := range raw {
		var str string
		if json.Unmarshal(v, &str) == nil {
			out[k] = str
			continue
		}
		switch t := strings.TrimSpace(string(v)); {
		case t == "null":
		case t == "true" || t == "false" || (t != "" && (t[0] == '-' || (t[0] >= '0' && t[0] <= '9'))):
			out[k] = t
		}
		// Nested objects/arrays are dropped.
	}
	*m = out
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// luaMeta mirrors the JSON shape Lua plugins emit.
// ─────────────────────────────────────────────────────────────────────────────

type luaMeta struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	MediaType     string   `json:"media_type"`
	PosterURL     string   `json:"poster_url"`
	FanartURL     string   `json:"fanart_url"`
	Plot          string   `json:"plot"`
	Year          int32    `json:"year"`
	Rating        float64  `json:"rating"`
	Genres        []string `json:"genres"`
	IsDir         bool     `json:"is_dir"`
	Category      string   `json:"category"`
	ParentID      string   `json:"parent_id"`
	ShowID        string   `json:"show_id"`
	SeasonNumber  int32    `json:"season_number"`
	EpisodeNumber int32    `json:"episode_number"`
	ProviderID    string   `json:"provider_id"`
	Metadata      flexMap  `json:"metadata"`
	Extra         flexMap  `json:"extra"`
	DirectStream  string   `json:"direct_stream_url"`
	IsExternal    bool     `json:"is_external"`
	LogoURL       string   `json:"logo_url"`
	BannerURL     string   `json:"banner_url"`
	// cards: place in a ranked row, label ("new", "new_episode")
	Rank  flexInt `json:"rank"`
	Badge string  `json:"badge"`
	// series details: the latest episode out
	LatestEpisode latestEpisode `json:"latest_episode"`
	// "seasonal" | "absolute" (see gen.EpisodeNumbering): on series details,
	// episodes and cards.
	EpisodeNumbering episodeNumbering `json:"episode_numbering"`

	// episode-specific
	ThumbnailURL string  `json:"thumbnail_url"`
	AirDate      string  `json:"air_date"`
	Duration     int32   `json:"duration"`
	Vote         float64 `json:"vote"`

	// season list for series details
	Seasons []struct {
		Number        int32  `json:"number"`
		Label         string `json:"label"`
		DirectoryID   string `json:"directory_id"`
		ID            string `json:"id"`
		PosterURL     string `json:"poster_url"`
		Year          int32  `json:"year"`
		EpisodeCount  int32  `json:"episode_count"`
		Overview      string `json:"overview"`
		SeasonAirDate string `json:"air_date"`
		// "season" (default) | "episode_range": a block of episodes of an
		// absolute-numbered series, first_episode..last_episode.
		Kind         seasonKind `json:"kind"`
		FirstEpisode flexInt    `json:"first_episode"`
		LastEpisode  flexInt    `json:"last_episode"`
	} `json:"seasons"`

	// typed details
	Runtime       string   `json:"runtime"`
	Cast          []string `json:"cast"`
	Directors     []string `json:"directors"`
	TrailerURL    string   `json:"trailer_url"`
	Released      string   `json:"released"`
	Tagline       string   `json:"tagline"`
	ContentRating string   `json:"content_rating"`
	Status        string   `json:"status"`
	TotalSeasons  int32    `json:"total_seasons"`
	TotalEpisodes int32    `json:"total_episodes"`
	Network       string   `json:"network"`

	// live
	ChannelName   string   `json:"channel_name"`
	ChannelLogo   string   `json:"channel_logo"`
	StreamStart   string   `json:"stream_start"`
	StreamEnd     string   `json:"stream_end"`
	SportCategory string   `json:"sport_category"`
	Teams         []string `json:"teams"`
	Competition   string   `json:"competition"`
	IsReplay      bool     `json:"is_replay"`

	// video
	ChannelURL    string   `json:"channel_url"`
	PublishedAt   string   `json:"published_at"`
	ViewCount     int64    `json:"view_count"`
	LikeCount     int64    `json:"like_count"`
	VideoDuration string   `json:"duration_str"`
	Tags          []string `json:"tags"`

	// music
	Artist      string   `json:"artist"`
	Album       string   `json:"album"`
	AlbumArtURL string   `json:"album_art_url"`
	TrackNumber int32    `json:"track_number"`
	DiscNumber  int32    `json:"disc_number"`
	Composers   []string `json:"composers"`
	LyricsURL   string   `json:"lyrics_url"`

	// podcast
	ShowName string `json:"show_name"`
	Author   string `json:"author"`
	AudioURL string `json:"audio_url"`
}

// audioDuration is a song's or podcast episode's length as the contract wants
// it ("3:45", "1:02:05"): duration_str when the plugin wrote one, else its
// duration in seconds. Empty when unknown.
func (lm luaMeta) audioDuration() string {
	if lm.VideoDuration != "" {
		return lm.VideoDuration
	}
	s := lm.Duration
	if s <= 0 {
		return ""
	}
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// populateDetails fills the typed details field of resp from a luaMeta.

func populateDetails(resp *gen.DetailsResponse, lm luaMeta) {
	if debugLog {
		log.Printf("[GetDetails] logoUrl=%q mediaType=%q", lm.LogoURL, lm.MediaType)
	}
	switch lm.MediaType {
	case models.TypeMovie:
		resp.Details = &gen.DetailsResponse_Movie{Movie: &gen.MovieDetails{
			Plot:          lm.Plot,
			Year:          lm.Year,
			Genres:        lm.Genres,
			Runtime:       lm.Runtime,
			Cast:          lm.Cast,
			Directors:     lm.Directors,
			TrailerUrl:    lm.TrailerURL,
			Released:      lm.Released,
			Tagline:       lm.Tagline,
			ContentRating: lm.ContentRating,
			PosterUrl:     lm.PosterURL,
			FanartUrl:     lm.FanartURL,
			LogoUrl:       lm.LogoURL,
		}}
	case models.TypeSeries:
		sd := &gen.SeriesDetails{
			Plot:           lm.Plot,
			Year:           lm.Year,
			Genres:         lm.Genres,
			Status:         lm.Status,
			ContentRating:  lm.ContentRating,
			Network:        lm.Network,
			EpisodeRuntime: lm.Runtime,
			Cast:           lm.Cast,
			Creators:       lm.Directors,
			TrailerUrl:     lm.TrailerURL,
			FirstAirDate:   lm.Released,
			PosterUrl:      lm.PosterURL,
			FanartUrl:      lm.FanartURL,
			LogoUrl:        lm.LogoURL,
		}
		sd.EpisodeNumbering = lm.seriesNumbering()
		sd.LatestEpisode = lm.LatestEpisode.proto(sd.EpisodeNumbering)
		for _, s := range lm.Seasons {
			dirID := s.DirectoryID
			if dirID == "" {
				dirID = s.ID
			}
			if dirID == "" {
				log.Printf("[GetDetails] season %d %q has empty dirID, skipping", s.Number, s.Label)
				continue
			}
			si := &gen.SeasonInfo{
				Number:       s.Number,
				Label:        s.Label,
				DirectoryId:  dirID,
				PosterUrl:    s.PosterURL,
				Year:         s.Year,
				EpisodeCount: s.EpisodeCount,
				Overview:     s.Overview,
				AirDate:      s.SeasonAirDate,
			}
			if s.Kind.isRange() {
				si.Kind = gen.SeasonKind_SEASON_KIND_EPISODE_RANGE
				si.FirstEpisode = int32(min(max(s.FirstEpisode, 0), 1<<30))
				si.LastEpisode = int32(min(max(s.LastEpisode, 0), 1<<30))
			}
			sd.Seasons = append(sd.Seasons, si)
		}
		if debugLog {
			log.Printf("[GetDetails] SeriesDetails fanartUrl=%q", sd.FanartUrl)
		}
		resp.Details = &gen.DetailsResponse_Series{Series: sd}
	case models.TypeEpisode:
		resp.Details = &gen.DetailsResponse_Episode{Episode: &gen.EpisodeDetails{
			Plot:             lm.Plot,
			ThumbnailUrl:     lm.ThumbnailURL,
			AirDate:          lm.AirDate,
			Duration:         lm.Duration,
			Vote:             lm.Vote,
			EpisodeNumber:    lm.EpisodeNumber,
			SeasonNumber:     lm.SeasonNumber,
			ShowId:           lm.ShowID,
			EpisodeNumbering: gen.EpisodeNumbering(lm.EpisodeNumbering),
		}}
	case models.TypeLive:
		resp.Details = &gen.DetailsResponse_Live{Live: &gen.LiveDetails{
			ChannelName:   lm.ChannelName,
			ChannelLogo:   lm.ChannelLogo,
			StreamStart:   lm.StreamStart,
			StreamEnd:     lm.StreamEnd,
			SportCategory: lm.SportCategory,
			Teams:         lm.Teams,
			Competition:   lm.Competition,
			IsReplay:      lm.IsReplay,
		}}
	case models.TypeVideo:
		resp.Details = &gen.DetailsResponse_Video{Video: &gen.VideoDetails{
			ChannelName: lm.ChannelName,
			ChannelUrl:  lm.ChannelURL,
			PublishedAt: lm.PublishedAt,
			ViewCount:   lm.ViewCount,
			LikeCount:   lm.LikeCount,
			Duration:    lm.VideoDuration,
			Tags:        lm.Tags,
		}}
	case models.TypeMusic:
		resp.Details = &gen.DetailsResponse_Music{Music: &gen.MusicDetails{
			Artist:      lm.Artist,
			Album:       lm.Album,
			AlbumArtUrl: lm.AlbumArtURL,
			Duration:    lm.audioDuration(),
			TrackNumber: lm.TrackNumber,
			DiscNumber:  lm.DiscNumber,
			Released:    lm.Released,
			Composers:   lm.Composers,
			Genres:      lm.Genres,
			LyricsUrl:   lm.LyricsURL,
		}}
	case models.TypePodcast:
		resp.Details = &gen.DetailsResponse_Podcast{Podcast: &gen.PodcastDetails{
			ShowName:      lm.ShowName,
			Author:        lm.Author,
			PublishedAt:   lm.PublishedAt,
			Duration:      lm.audioDuration(),
			EpisodeNumber: lm.EpisodeNumber,
			SeasonNumber:  lm.SeasonNumber,
			AudioUrl:      lm.AudioURL,
			Tags:          lm.Tags,
		}}
	}
}

func luaMetaToCatalogItem(lm luaMeta) *gen.CatalogItem {
	extra := map[string]string{}
	for k, v := range lm.Metadata {
		extra[k] = v
	}
	for k, v := range lm.Extra {
		extra[k] = v
	}
	if lm.Category != "" {
		extra["category"] = lm.Category
	}
	if lm.FanartURL != "" {
		extra["fanart_url"] = lm.FanartURL
	}
	if lm.Plot != "" {
		extra["plot"] = lm.Plot
	}
	if len(lm.Genres) > 0 {
		extra["genres"] = strings.Join(lm.Genres, ",")
	}
	posterURL := lm.PosterURL
	if posterURL == "" && lm.ThumbnailURL != "" {
		posterURL = lm.ThumbnailURL
	}
	return &gen.CatalogItem{
		Id:               lm.ID,
		Title:            lm.Title,
		MediaType:        lm.MediaType,
		PosterUrl:        posterURL,
		Year:             lm.Year,
		Rating:           lm.Rating,
		IsDir:            lm.IsDir,
		ProviderId:       lm.ProviderID,
		ShowId:           lm.ShowID,
		ParentId:         lm.ParentID,
		SeasonNumber:     lm.SeasonNumber,
		EpisodeNumber:    lm.EpisodeNumber,
		DirectStreamUrl:  lm.DirectStream,
		IsExternal:       lm.IsExternal,
		Extra:            extra,
		LogoUrl:          lm.LogoURL,
		BannerUrl:        lm.BannerURL,
		Rank:             int32(min(max(int(lm.Rank), 0), 999)),
		Badge:            cardBadge(lm.Badge),
		EpisodeNumbering: lm.seriesNumbering(),
	}
}

func luaMetasToCatalogItems(lms []luaMeta) []*gen.CatalogItem {
	out := make([]*gen.CatalogItem, 0, len(lms))
	for i, lm := range lms {
		if debugLog && i < 3 {
			log.Printf("[catalog-dbg] item[%d] id=%q poster=%q fanart=%q", i, lm.ID, lm.PosterURL, lm.FanartURL)
		}
		out = append(out, luaMetaToCatalogItem(lm))
	}
	return out
}

func luaMetaToEpisodeInfo(lm luaMeta) *gen.EpisodeInfo {
	return &gen.EpisodeInfo{
		Id:               lm.ID,
		Title:            lm.Title,
		EpisodeNumber:    lm.EpisodeNumber,
		SeasonNumber:     lm.SeasonNumber,
		ThumbnailUrl:     lm.ThumbnailURL,
		AirDate:          lm.AirDate,
		Duration:         lm.Duration,
		Vote:             lm.Vote,
		Plot:             lm.Plot,
		ShowId:           lm.ShowID,
		ParentId:         lm.ParentID,
		Extra:            map[string]string(lm.Extra),
		EpisodeNumbering: gen.EpisodeNumbering(lm.EpisodeNumbering),
	}
}

// luaCallLuaMetasPaged is luaCallLuaMetas plus has_more: only the plugin's own
// value from the {items, has_more} form counts. A plain array is a single
// page, so has_more stays false and the clients stop asking for the next one.
func luaCallLuaMetasPaged(ctx context.Context, pluginID, ep string, args map[string]any, profileID string) ([]luaMeta, bool, error) {
	b, err := engine.LuaPlugins.CallEntrypointJSONCtx(ctx, pluginID, ep, args, profileID)
	if err != nil {
		return nil, false, err
	}
	lms, hasMore, err := luaMetasFromJSON(b)
	if err != nil {
		return nil, false, err
	}
	return lms, hasMore, nil
}

// luaMetasFromJSON parses a JSON payload as []luaMeta, from a plain array or
// an {items: [], has_more: bool} object.
func luaMetasFromJSON(b json.RawMessage) ([]luaMeta, bool, error) {
	if isNullJSON(b) || string(b) == "{}" {
		return nil, false, nil
	}
	var wrapper struct {
		Items   []luaMeta `json:"items"`
		HasMore bool      `json:"has_more"`
	}
	if err := json.Unmarshal(b, &wrapper); err == nil && wrapper.Items != nil {
		return wrapper.Items, wrapper.HasMore, nil
	}
	var lms []luaMeta
	if err := json.Unmarshal(b, &lms); err == nil {
		return lms, false, nil
	}
	n := min(len(b), 200)
	return nil, false, fmt.Errorf("unexpected lua result shape: %s", string(b[:n]))
}

// isNullJSON reports whether b represents a JSON null or is empty.
func isNullJSON(b json.RawMessage) bool {
	return len(b) == 0 || string(b) == "null"
}

// flexStrings is a list of strings that never fails the decode around it:
// an empty Lua table ({}), a single string, numbers (turned into strings) and
// junk entries (dropped) are all accepted.
type flexStrings []string

func (s *flexStrings) UnmarshalJSON(b []byte) error {
	*s = nil
	var one string
	if json.Unmarshal(b, &one) == nil {
		if one != "" {
			*s = flexStrings{one}
		}
		return nil
	}
	var raw []json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	for _, v := range raw {
		var str string
		if json.Unmarshal(v, &str) == nil {
			if str != "" {
				*s = append(*s, str)
			}
			continue
		}
		if t := strings.TrimSpace(string(v)); t != "" && (t[0] == '-' || (t[0] >= '0' && t[0] <= '9')) {
			*s = append(*s, t)
		}
	}
	return nil
}

// flexInt is an integer that never fails the decode around it: a Lua number
// may arrive as 3, 3.0 or "3"; anything else is 0.
type flexInt int64

func (n *flexInt) UnmarshalJSON(b []byte) error {
	*n = 0
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= -1e15 && f <= 1e15 {
		*n = flexInt(f)
	}
	return nil
}

// cardBadge: a short lowercase token ("new", "new_episode"); anything else
// longer than a label is dropped. Values are the clients' business.
func cardBadge(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 32 {
		return ""
	}
	return s
}

// latestEpisode is a series' latest episode out; an empty Lua table ([]) or
// any other shape decodes to "unknown".
type latestEpisode struct {
	Season  int32
	Episode int32
	AirDate string
}

func (l *latestEpisode) UnmarshalJSON(b []byte) error {
	*l = latestEpisode{}
	var raw struct {
		Season  flexInt `json:"season_number"`
		Episode flexInt `json:"episode_number"`
		AirDate string  `json:"air_date"`
	}
	if json.Unmarshal(b, &raw) == nil {
		l.Season, l.Episode, l.AirDate = int32(raw.Season), int32(raw.Episode), raw.AirDate
	}
	return nil
}

func (l latestEpisode) proto(n gen.EpisodeNumbering) *gen.LatestEpisode {
	if l.Episode <= 0 {
		return nil
	}
	return &gen.LatestEpisode{SeasonNumber: max(l.Season, 0), EpisodeNumber: l.Episode, AirDate: l.AirDate,
		EpisodeNumbering: n}
}

// episodeNumbering is gen.EpisodeNumbering from Lua: "seasonal" / "absolute"
// (any case), or the enum's number; anything else is UNSPECIFIED.
type episodeNumbering gen.EpisodeNumbering

func (n *episodeNumbering) UnmarshalJSON(b []byte) error {
	*n = episodeNumbering(gen.EpisodeNumbering_EPISODE_NUMBERING_UNSPECIFIED)
	var str string
	if json.Unmarshal(b, &str) != nil {
		str = string(b)
	}
	switch strings.ToLower(strings.TrimSpace(str)) {
	case "seasonal", "1":
		*n = episodeNumbering(gen.EpisodeNumbering_EPISODE_NUMBERING_SEASONAL)
	case "absolute", "2":
		*n = episodeNumbering(gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE)
	}
	return nil
}

// seasonKind is gen.SeasonKind from Lua: "episode_range" (or 1) is a block
// of episodes; anything else is a real season.
type seasonKind gen.SeasonKind

func (k *seasonKind) UnmarshalJSON(b []byte) error {
	*k = seasonKind(gen.SeasonKind_SEASON_KIND_SEASON)
	var str string
	if json.Unmarshal(b, &str) != nil {
		str = string(b)
	}
	switch strings.ToLower(strings.TrimSpace(str)) {
	case "episode_range", "1":
		*k = seasonKind(gen.SeasonKind_SEASON_KIND_EPISODE_RANGE)
	}
	return nil
}

func (k seasonKind) isRange() bool {
	return gen.SeasonKind(k) == gen.SeasonKind_SEASON_KIND_EPISODE_RANGE
}

// seriesNumbering: the plugin's episode_numbering; a plugin that pages its
// seasons as episode ranges without saying it numbers absolutely does.
func (lm luaMeta) seriesNumbering() gen.EpisodeNumbering {
	if n := gen.EpisodeNumbering(lm.EpisodeNumbering); n != gen.EpisodeNumbering_EPISODE_NUMBERING_UNSPECIFIED {
		return n
	}
	for _, s := range lm.Seasons {
		if s.Kind.isRange() {
			return gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE
		}
	}
	return gen.EpisodeNumbering_EPISODE_NUMBERING_UNSPECIFIED
}
