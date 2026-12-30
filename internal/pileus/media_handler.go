package pileus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/downloads"
	"mycelium/internal/engine"
	"mycelium/internal/managers"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// MediaHandler implements gen.MediaPipelineServer; every method delegates to
// the plugin's PipelineProvider (lookupBackend).
type MediaHandler struct {
	gen.UnimplementedMediaPipelineServer
}

func NewMediaHandler() *MediaHandler { return &MediaHandler{} }

// parseHTTPHostHint interprets a client's x-http-host (host, host:port or
// scheme://host[:port]) and returns the host[:port] and scheme ("" if none)
// to build proxy URLs with. ok is false for loopback, useless to a remote
// player.
func parseHTTPHostHint(v, defaultPort string) (hostPort, scheme string, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", "", false
	}
	if strings.Contains(v, "://") {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || isLoopbackHost(u.Hostname()) {
			return "", "", false
		}
		return u.Host, u.Scheme, true
	}
	if host, port, err := net.SplitHostPort(v); err == nil {
		if isLoopbackHost(host) {
			return "", "", false
		}
		return net.JoinHostPort(host, port), "", true
	}
	if isLoopbackHost(v) {
		return "", "", false
	}
	return net.JoinHostPort(v, defaultPort), "", true
}

// splitServerHost parses the operator-set server_host / MYCELIUM_SERVER_HOST
// (host, host:port or scheme://host[:port]; loopback allowed). A bare host
// gets defaultPort.
func splitServerHost(v, defaultPort string) (hostPort, scheme string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", ""
	}
	if strings.Contains(v, "://") {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return "", ""
		}
		return u.Host, u.Scheme
	}
	if _, _, err := net.SplitHostPort(v); err == nil {
		return v, ""
	}
	return net.JoinHostPort(v, defaultPort), ""
}

func isLoopbackHost(h string) bool {
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return strings.EqualFold(h, "localhost")
}

// redactProxyURL drops the query of a /proxy/* URL before logging: it
// carries the upstream URL and cookies.
func redactProxyURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host + u.Path
	}
	return "(redacted)"
}

// upstreamHost is all that gets logged of an upstream URL: path and query
// often carry tokens.
func upstreamHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return "(url non valido)"
}

func (h *MediaHandler) GetCatalog(ctx context.Context, req *gen.CatalogRequest) (*gen.CatalogResponse, error) {
	page := max(int(req.Page), 1)

	// Shared, profile-independent response cache (pluginID+catalogID+page),
	// with a stale copy served while the page refreshes (catalog_swr.go).
	b, err := lookupBackend(req.PluginId)
	if err != nil {
		return nil, err
	}
	var store catalogStore
	if managers.Redis != nil {
		store = managers.Redis
	}
	catalogID := req.CatalogId
	resp, err := cachedCatalogPage(ctx, store,
		managers.CatalogCacheKey(req.PluginId, catalogID, page),
		catalogCacheTTL(req.PluginId, catalogID),
		func(fctx context.Context) ([]*gen.CatalogItem, bool, error) {
			return b.GetCatalog(fctx, catalogID, page)
		})
	if err != nil {
		log.Printf("[pileus/media] GetCatalog %s/%s: %v", req.PluginId, catalogID, err)
		return nil, wrapInternal(err)
	}
	updateCatalogCount(req.PluginId, catalogID, page, len(resp.Items))
	return resp, nil
}

// updateCatalogCount refreshes the page-1 item count ListPlugins uses to
// hide empty auto_hide_when_empty catalogs (fire-and-forget, needs Redis).
// emptyCatalogCountTTL caps how long a zero count (carousel hidden) is kept.
const emptyCatalogCountTTL = 2 * time.Minute

func updateCatalogCount(pluginID, catalogID string, page, count int) {
	if page != 1 || managers.Redis == nil {
		return
	}
	ttl := autoHideCatalogTTL(pluginID, catalogID)
	if ttl <= 0 {
		return
	}
	// A zero count hides the carousel: keep it short-lived.
	if count == 0 && ttl > emptyCatalogCountTTL {
		ttl = emptyCatalogCountTTL
	}
	cCtx, cCancel := context.WithTimeout(context.Background(), 2*time.Second)
	core.SafeGo("pileus/catalog-count-store", func() {
		defer cCancel()
		_ = managers.Redis.Set(cCtx, managers.CatalogCountKey(pluginID, catalogID),
			strconv.Itoa(count), ttl)
	})
}

// catalogCacheTTL is the cache lifetime of a catalog page: the manifest's
// cache_ttl_seconds, or the one catalog_list gave for a run-time catalog,
// else 15 minutes (5 for a run-time catalog not seen yet).
func catalogCacheTTL(pluginID, catalogID string) time.Duration {
	const def = 15 * time.Minute
	for _, mf := range engine.LuaPlugins.GetMeta() {
		if mf.ID != pluginID {
			continue
		}
		for _, c := range mf.Exposes.Catalogs {
			if c.ID == catalogID && c.CacheTTLSeconds > 0 {
				return time.Duration(c.CacheTTLSeconds) * time.Second
			}
		}
		// A catalog built at run time (catalog_list): its own TTL (catalog_ttl.go).
		if ttl, ok := dynamicCatalogTTL(pluginID, catalogID); ok {
			return ttl
		}
		if _, ok := mf.Entrypoints[engine.EPGetCatalogList]; ok {
			return dynamicCatalogDefault
		}
		break
	}
	return def
}

// autoHideCatalogTTL returns the TTL of an auto_hide count key, 0 when the
// catalog isn't auto_hide. Handles static and catalog_list catalogs.
func autoHideCatalogTTL(pluginID, catalogID string) time.Duration {
	for _, mf := range engine.LuaPlugins.GetMeta() {
		if mf.ID != pluginID {
			continue
		}
		// Check static manifest first (fast path, no Lua call).
		for _, c := range mf.Exposes.Catalogs {
			if c.ID == catalogID && c.AutoHideWhenEmpty {
				if c.CacheTTLSeconds > 0 {
					return time.Duration(c.CacheTTLSeconds) * time.Second
				}
				return 5 * time.Minute
			}
		}
		// Dynamic catalog_list: all its catalogs are auto_hide.
		if _, ok := mf.Entrypoints[engine.EPGetCatalogList]; ok {
			if ttl, ok := dynamicCatalogTTL(pluginID, catalogID); ok {
				return ttl
			}
			return dynamicCatalogDefault
		}
	}
	return 0
}

func (h *MediaHandler) GetSearchFilters(ctx context.Context, req *gen.SearchFiltersRequest) (*gen.SearchFiltersResponse, error) {
	b, err := lookupBackend(req.PluginId)
	if err != nil {
		// Unknown plugin: empty filters, not an error.
		return &gen.SearchFiltersResponse{}, nil
	}
	filters, err := b.GetSearchFilters(ctx)
	if err != nil {
		// UNAVAILABLE: the plugin has filters but can't produce them now; the
		// client retries instead of hiding the filters button.
		return nil, err
	}
	return &gen.SearchFiltersResponse{Filters: filters}, nil
}

func (h *MediaHandler) Search(ctx context.Context, req *gen.SearchRequest) (*gen.SearchResponse, error) {
	page := max(int(req.Page), 1)
	b, err := lookupBackend(req.PluginId)
	if err != nil {
		return nil, err
	}
	items, hasMore, err := b.Search(ctx, req.Query, page, req.Filters)
	if err != nil {
		return nil, wrapInternal(err)
	}
	return &gen.SearchResponse{Items: items, HasMore: hasMore}, nil
}

func (h *MediaHandler) GetDetails(ctx context.Context, req *gen.DetailsRequest) (*gen.DetailsResponse, error) {
	b, err := lookupBackend(req.PluginId)
	if err != nil {
		return nil, err
	}
	resp, err := b.GetDetails(ctx, req.MediaId)
	if err != nil {
		return nil, wrapInternal(err)
	}
	return resp, nil
}

func (h *MediaHandler) Browse(ctx context.Context, req *gen.BrowseRequest) (*gen.BrowseResponse, error) {
	dirID := req.ParentId
	if req.ChildId != "" {
		dirID = req.ChildId
	}
	page := max(int(req.Page), 1)
	b, err := lookupBackend(req.PluginId)
	if err != nil {
		return nil, err
	}
	resp, err := b.Browse(ctx, dirID, page)
	if err != nil {
		return nil, wrapInternal(err)
	}
	return resp, nil
}

func (h *MediaHandler) GetStreams(ctx context.Context, req *gen.StreamsRequest) (*gen.StreamsResponse, error) {
	b, err := lookupBackend(req.PluginId)
	if err != nil {
		return nil, err
	}
	sources, err := b.GetStreams(ctx, req.MediaId)
	if err != nil {
		return nil, wrapInternal(err)
	}
	return &gen.StreamsResponse{Sources: sources}, nil
}

func (h *MediaHandler) ResolveStream(req *gen.ResolveRequest, stream gen.MediaPipeline_ResolveStreamServer) error {
	ctx := stream.Context()
	sender := newResolveSender(stream)
	defer sender.close()
	stopKeepAlive := sender.keepAlive(ctx, resolveKeepAliveEvery)
	defer stopKeepAlive()
	sendProgress := sender.progress
	// Plugin progress (mycelium.progress) is forwarded live, best-effort. Once
	// ctx is done the stream is being torn down: a timed-out Lua goroutine may
	// still call progress, so the send is skipped.
	onProgress := func(status, message string) {
		if ctx.Err() != nil {
			return
		}
		if err := sendProgress(status, message); err != nil {
			log.Printf("[pileus/media] ResolveStream %s/%s: progress send: %v", req.PluginId, req.StreamId, err)
		}
	}

	// One device playing per profile (managers.PlaybackLeases): checked before
	// the plugin runs, claimed once the resolve succeeds.
	deviceID, _ := ctx.Value(ctxKeyDeviceID{}).(string)
	profileID := profileIDFromCtx(ctx)
	// A "watch here" takes the lease only once the resolve succeeds: a failed
	// or abandoned attempt leaves the other device playing.
	if holder := managers.PlaybackLeases.Holder(profileID, deviceID); holder != "" && !req.TakeOver {
		return playbackInUseError(holder)
	}

	b, err := lookupBackend(req.PluginId)
	if err != nil {
		return err
	}

	// Shared with a warm or another device's Play of the same stream already
	// resolving (resolve_flight.go). While it runs, no warm starts.
	flightKey := resolveFlightKeyCtx(ctx, req.PluginId, req.StreamId)
	resolveStart := time.Now()
	// A live stream someone is watching: the same link, so the proxy fetches
	// it once for every player (live_share.go).
	viewer := viewerFromCtx(ctx)
	rs := liveShared(req.PluginId, req.StreamId, viewer)
	var joined, joinedWarm bool
	if rs != nil {
		log.Printf("[pileus/media] ResolveStream %s/%s: live già in visione, link condiviso", req.PluginId, req.StreamId)
	} else {
		resolvesInFlight.Add(1)
		rs, joined, joinedWarm, err = resolveShared(ctx, req.PluginId, req.StreamId, false, onProgress,
			func(rctx context.Context, p engine.ProgressFunc) (*ResolvedStream, error) {
				return b.ResolveStream(rctx, req.StreamId, p)
			})
		resolvesInFlight.Add(-1)
		if err == nil {
			rs = liveShareStore(req.PluginId, req.StreamId, viewer, rs)
		}
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			// The user backed out; the resolve itself goes on and fills the cache.
			return status.FromContextError(cerr).Err()
		}
		log.Printf("[pileus/media] ResolveStream %s/%s: %v", req.PluginId, req.StreamId, err)
		return wrapInternal(err)
	}
	warmStats.recordResolve(time.Since(resolveStart), joined)
	// Checked after the resolve: a warm this Play joined is completed by now.
	if warmer.takeHit(flightKey) {
		warmStats.hits.Add(1)
		if joinedWarm {
			warmStats.hitsInflight.Add(1)
		}
	}
	// Just resolved, so the plugin's cache is warm: no warm needed for a while.
	warmer.markRecent(flightKey)
	rawURL, headers, isLive, extra := rs.URL, rs.Headers, rs.IsLive, rs.Extra
	// Sniffed header names can be lowercase; the lookups below are canonical.
	headers = canonicalHeaderKeys(headers)

	urlLower := strings.ToLower(rawURL)
	isHLS := strings.Contains(urlLower, ".m3u8") || strings.Contains(urlLower, "/playlist/")

	// The plugin's extra fields reach the client untouched: their meaning is
	// between plugin and client.
	extraOut := map[string]string{}
	for k, v := range extra {
		extraOut[k] = v
	}

	// Playback lease + session tracking. The session is keyed by a random token
	// (the uid of every /proxy URL minted below), so two devices on one profile
	// never share a session.
	userID := profileID
	if userID == "" {
		userID = deviceID
	}
	sessionToken := ""
	if userID != "" {
		if req.TakeOver {
			// "Watch here": the other device learns it from its next /proxy fetch
			// (409) or heartbeat (playback_elsewhere).
			if prev := managers.PlaybackLeases.TakeOver(profileID, deviceID); prev != "" {
				log.Printf("[pileus/media] profilo %s: riproduzione spostata da %s a %s", profileID, prev, deviceID)
			}
		} else if holder, ok := managers.PlaybackLeases.Claim(profileID, deviceID); !ok {
			return playbackInUseError(holder)
		}
		totalSec := 0.0
		if ds, ok := extraOut["duration_sec"]; ok {
			totalSec, _ = strconv.ParseFloat(ds, 64)
		}
		sessionToken = newID()
		managers.Sessions.Register(sessionToken, &managers.StreamSession{
			UserID:    userID,
			ProfileID: profileID,
			DeviceID:  deviceID,
			Remote:    viewer.Remote,
			Caps:      viewer.Caps,
			PluginID:  req.PluginId,
			SourceID:  req.StreamId,
			IsLive:    isLive,
			TotalSec:  totalSec,
			StartSec:  req.StartPositionSec,
		})
	}

	// direct_stream plugins: the resolved URL goes to the player as-is (keeps
	// the origin's native Range support, no proxy time limits) — unless the
	// resolve asked for the proxy (rs.Proxy).
	if skipProxy(req.PluginId, rs) {
		resp := &gen.ResolveResponse{ResolvedUrl: rawURL, IsLive: isLive}
		if headers != nil {
			resp.HttpHeaders = headers
		}
		if len(extraOut) > 0 {
			resp.Extra = extraOut
		}
		return sender.result(resp)
	}

	// The player never gets a raw upstream URL: everything goes through the
	// proxy, which handles CORS and keeps upstream tokens/cookies server-side.
	proxyScheme, proxyHost := clientProxyBase(ctx)
	proxyURL := mintProxyURL(proxyScheme, proxyHost, req.PluginId, req.StreamId, rawURL, headers, sessionToken, isHLS, rs.Subtitles)

	if isHLS {
		log.Printf("[pileus/media] ResolveStream: HLS→proxy %s", redactProxyURL(proxyURL))

		// Pre-buffer the head of the stream before {result}: warm the playlist and
		// first segments into the proxy cache and narrate the wait ({progress},
		// status "loading"). Best-effort and time-capped: any failure just means no
		// warm cache. See prebuffer.go and docs/pileus-contract.md.
		_ = prebufferHLS(ctx, req.PluginId, rawURL, headers, isLive, req.StartPositionSec, sendProgress)
		if cerr := ctx.Err(); cerr != nil {
			// The user backed out: don't Send on a dead stream.
			return status.FromContextError(cerr).Err()
		}

		return sender.result(&gen.ResolveResponse{ResolvedUrl: proxyURL, IsLive: isLive, Extra: extraOut})
	}

	log.Printf("[pileus/media] ResolveStream: non-HLS→proxy %s", redactProxyURL(proxyURL))
	// No HttpHeaders: they are for the upstream and already travel inside the
	// proxy URL.
	resp := &gen.ResolveResponse{
		ResolvedUrl: proxyURL,
		IsLive:      isLive,
	}
	if len(extraOut) > 0 {
		resp.Extra = extraOut
	}
	return sender.result(resp)
}

// clientProxyBase is how the calling client reaches mycelium's HTTP server
// (scheme, host:port), for /proxy and download URLs.
// tailnetMatcher tells whether a host or address names this server on its
// tailnet; unset while remote access is off.
var tailnetMatcher atomic.Pointer[func(string) bool]

// SetTailnetHostMatcher installs the remote-access check (nil removes it).
func SetTailnetHostMatcher(f func(string) bool) {
	if f == nil {
		tailnetMatcher.Store(nil)
		return
	}
	tailnetMatcher.Store(&f)
}

func isTailnetHost(host string) bool {
	f := tailnetMatcher.Load()
	return f != nil && (*f)(host)
}

func clientProxyBase(ctx context.Context) (proxyScheme, proxyHost string) {
	httpPort := managers.Settings.ServerPort()
	// Precedence, strongest first:
	//  1. x-http-host / x-http-scheme — the address the client says it
	//     reached the server at (Pileus sends it on every call; on the
	//     gRPC-web path the bridge derives it from Host / X-Forwarded-*, so it
	//     is the browser's own origin and scheme). It is what certainly works
	//     for that client, scheme included: an https page gets https URLs.
	//     Loopback is ignored.
	//  2. A client on the tailnet (internal/remote) that sent no address: the
	//     tailnet address it dialed.
	//  3. server_host / MYCELIUM_SERVER_HOST — only for clients that say
	//     nothing (older or third-party ones), e.g. behind Docker's bridge
	//     network, where the connection's local address is the container's.
	//     It may include a scheme ("https://media.example.com").
	//  4. peer.LocalAddr — the local address of the native gRPC connection,
	//     what the client dialed (right with host networking).
	//  5. http://127.0.0.1 — last resort (player on the same machine).
	var hintHost, hintScheme, mdScheme string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("x-http-scheme"); len(vals) > 0 && (vals[0] == "http" || vals[0] == "https") {
			mdScheme = vals[0]
		}
		if vals := md.Get("x-http-host"); len(vals) > 0 && vals[0] != "" {
			hint := strings.TrimSpace(vals[0])
			if host, scheme, hok := parseHTTPHostHint(hint, httpPort); hok {
				hintHost, hintScheme = host, scheme
				// A bare name is a browser on the default port of its scheme
				// (https://<name>/ → 443, http:// → 80): a page served by a
				// reverse proxy or on the tailnet name. Pileus always adds the
				// port otherwise (LAN: :8000), so no port means none.
				if !strings.Contains(hint, "://") {
					if _, _, err := net.SplitHostPort(hint); err != nil {
						hintHost = hint
					}
				}
			}
		}
	}
	if hintHost != "" {
		scheme := hintScheme
		if scheme == "" {
			scheme = mdScheme
		}
		if scheme == "" {
			scheme = "http"
		}
		return scheme, hintHost
	}
	scheme := mdScheme
	if scheme == "" {
		scheme = "http"
	}
	localHost := ""
	if pr, ok := peer.FromContext(ctx); ok && pr.LocalAddr != nil {
		if host, _, err := net.SplitHostPort(pr.LocalAddr.String()); err == nil {
			if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
				localHost = net.JoinHostPort(host, httpPort)
				if isTailnetHost(host) {
					return scheme, localHost
				}
			}
		}
	}
	serverHost := managers.Settings.GetString("server_host", "")
	if serverHost == "" {
		serverHost = os.Getenv("MYCELIUM_SERVER_HOST")
	}
	if serverHost != "" {
		if host, sScheme := splitServerHost(serverHost, httpPort); host != "" {
			if sScheme != "" {
				scheme = sScheme
			}
			return scheme, host
		}
	}
	if localHost != "" {
		return scheme, localHost
	}
	return scheme, "127.0.0.1:" + httpPort
}

// mintProxyURL builds the signed /proxy URL of a resolved stream: the
// playlist proxy for HLS (with a sid, so the proxy can re-resolve an
// expired token), the segment proxy otherwise. sessionToken becomes the uid
// ("" for none). subs (external subtitle tracks) ride along as xsub, HLS only.
func mintProxyURL(proxyScheme, proxyHost, pluginID, streamID, rawURL string, headers map[string]string, sessionToken string, isHLS bool, subs []core.ExtSubtitle) string {
	b64 := func(s string) string {
		return base64.URLEncoding.WithPadding(base64.NoPadding).EncodeToString([]byte(s))
	}
	uidParam := ""
	if sessionToken != "" {
		uidParam = "&uid=" + url.QueryEscape(sessionToken)
	}
	origin := ""
	if headers != nil {
		if v := headers["Referer"]; v != "" {
			origin = v
		} else {
			origin = headers["Origin"]
		}
	}
	cookie := ""
	if headers != nil {
		cookie = headers["Cookie"]
	}
	// Other captured headers (UA, Accept, …) travel as xhdr so the proxy
	// replays them upstream.
	xhdrParam := ""
	if headers != nil {
		skipH := map[string]bool{
			"Referer": true, "referer": true,
			"Cookie": true, "cookie": true,
			"Origin": true, "origin": true,
		}
		extra := make(map[string]string)
		for k, v := range headers {
			if !skipH[k] {
				extra[k] = v
			}
		}
		if len(extra) > 0 {
			if j, jerr := json.Marshal(extra); jerr == nil {
				xhdrParam = "&xhdr=" + url.QueryEscape(b64(string(j)))
			}
		}
	}
	// vpnParam pins every proxied URL to the plugin's egress profile
	// ("&vpn=1&egr=<name>"), empty when its video flow goes direct.
	vpnParam := ""
	if egr := engine.LuaPlugins.PluginEgress(pluginID); egr != "" && egr != managers.EgressDirect {
		vpnParam = "&vpn=1&egr=" + url.QueryEscape(egr)
	}

	if isHLS {
		// A sid lets the proxy re-resolve when the upstream rejects the token (live
		// or VOD).
		sidParam := ""
		if pluginID != "" && streamID != "" {
			sid := b64(pluginID + "\x00" + streamID)
			sidParam = "&sid=" + url.QueryEscape(sid)
		}
		xsubParam := ""
		if x := core.EncodeExtSubs(subs); x != "" {
			xsubParam = "&xsub=" + x
		}
		return core.AppendProxySig(fmt.Sprintf("%s://%s/proxy/playlist.m3u8?data=%s&origin=%s&cookies=%s%s%s%s%s%s",
			proxyScheme, proxyHost, b64(rawURL), b64(origin), b64(cookie), sidParam, uidParam, xhdrParam, vpnParam, xsubParam))
	}
	return core.AppendProxySig(fmt.Sprintf("%s://%s/proxy/segment.ts?data=%s&origin=%s&cookies=%s%s%s%s",
		proxyScheme, proxyHost, b64(rawURL), b64(origin), b64(cookie), uidParam, xhdrParam, vpnParam))
}

func (h *MediaHandler) UpdateProgress(ctx context.Context, req *gen.ProgressRequest) (*gen.ProgressResponse, error) {
	deviceID, _ := ctx.Value(ctxKeyDeviceID{}).(string)
	clientID := deviceID
	if clientID == "" {
		clientID = "unknown"
	}
	movedTo := "" // another device took this profile's playback over
	if pid := profileIDFromCtx(ctx); pid != "" {
		// Cached (profileState): the interceptor checked this row on the way in.
		if exists, _, err := profileState(pid); err != nil || !exists {
			return nil, status.Error(codes.NotFound, "unknown profile")
		}
		clientID = pid
		// The player's heartbeat keeps the lease alive while paused (no segment
		// traffic) and for direct_stream plugins. A device that lost the lease still
		// saves its progress. A replay of progress written offline (a download
		// watched on a train, sent once back online) only saves: nothing is
		// playing, and claiming would refuse the TV for the next 90 s.
		if !progressReplay(ctx) {
			if holder, ok := managers.PlaybackLeases.Claim(pid, deviceID); !ok {
				movedTo = holder
			}
		}
	}
	if progressReplay(ctx) {
		// Saved offline and sent only now: meanwhile another device may have gone
		// on with the series, and this older episode must not take its place.
		past, err := managers.DB.SeriesPastEpisode(clientID, req.PluginId, req.ParentId, req.MediaId, req.SeasonNumber, req.EpisodeNumber)
		if err != nil {
			log.Printf("[pileus/media] UpdateProgress: %v", err)
			return nil, status.Error(codes.Internal, "salvataggio avanzamento non riuscito")
		}
		if past {
			return &gen.ProgressResponse{Ok: true}, nil
		}
	}
	err := managers.DB.UpsertProgress(
		clientID, req.PluginId, req.MediaId, req.ParentId,
		req.NavigationContext, req.Title, req.Poster,
		float64(req.CurrentPosition), float64(req.TotalDuration),
		req.Rating, req.Genres, req.Plot, req.Year,
		req.SeasonNumber, req.EpisodeNumber, int32(req.EpisodeNumbering),
	)
	if err != nil {
		// A real error, not Ok=false: clients only look at the RPC outcome.
		log.Printf("[pileus/media] UpdateProgress: %v", err)
		return nil, status.Error(codes.Internal, "salvataggio avanzamento non riuscito")
	}
	resp := &gen.ProgressResponse{Ok: true}
	if movedTo != "" {
		resp.PlaybackElsewhere, resp.PlayingOn = true, DeviceDisplayName(movedTo)
	}
	return resp, nil
}

// progressReplay: the client marks progress it saved while the server was
// unreachable and sends later with this header (Pileus' offline queue).
func progressReplay(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	vals := md.Get("x-progress-replay")
	return len(vals) > 0 && vals[0] == "1"
}

func (h *MediaHandler) DeleteProgress(ctx context.Context, req *gen.DeleteProgressRequest) (*gen.DeleteProgressResponse, error) {
	deviceID, _ := ctx.Value(ctxKeyDeviceID{}).(string)
	clientID := deviceID
	if clientID == "" {
		clientID = "unknown"
	}
	if pid := profileIDFromCtx(ctx); pid != "" {
		// Cached (profileState): the interceptor checked this row on the way in.
		if exists, _, err := profileState(pid); err != nil || !exists {
			return nil, status.Error(codes.NotFound, "unknown profile")
		}
		clientID = pid
	}
	err := managers.DB.DeleteProgress(clientID, req.PluginId, req.MediaId)
	if err != nil {
		// A real error, not Ok=false: clients only look at the RPC outcome.
		log.Printf("[pileus/media] DeleteProgress: %v", err)
		return nil, status.Error(codes.Internal, "rimozione da Continua a guardare non riuscita")
	}
	return &gen.DeleteProgressResponse{Ok: true}, nil
}

func (h *MediaHandler) GetContinueWatching(ctx context.Context, req *gen.ContinueWatchingRequest) (*gen.ContinueWatchingResponse, error) {
	deviceID, _ := ctx.Value(ctxKeyDeviceID{}).(string)
	clientID := deviceID
	if clientID == "" {
		clientID = "unknown"
	}
	if pid := profileIDFromCtx(ctx); pid != "" {
		// Cached (profileState): the interceptor checked this row on the way in.
		if exists, _, err := profileState(pid); err != nil || !exists {
			return nil, status.Error(codes.NotFound, "unknown profile")
		}
		clientID = pid
	}
	limit := int(req.Limit)
	if limit <= 0 {
		limit = 20
	}

	entries, err := managers.DB.GetContinueWatchingFor(clientID, limit, req.ParentId, req.PluginId)
	if err != nil {
		log.Printf("[pileus/media] GetContinueWatching: %v", err)
		return nil, status.Error(codes.Internal, "errore recupero cronologia")
	}

	items := make([]*gen.ContinueWatchingItem, 0, len(entries))
	// Only a series row (a parent_id) can carry the badge: a list of movies,
	// or an empty one, needs no new-episode check at all.
	var news map[[2]string]bool
	for _, e := range entries {
		if e.ParentId != "" {
			news = newEpisodeSet(clientID, nil, false)
			break
		}
	}
	for _, e := range entries {
		badge := ""
		if e.ParentId != "" && news[[2]string{e.ProviderID, e.ParentId}] {
			badge = BadgeNewEpisode
		}
		items = append(items, &gen.ContinueWatchingItem{
			Badge:             badge,
			PluginId:          e.ProviderID,
			MediaId:           e.PlayableID,
			ParentId:          e.ParentId,
			NavigationContext: e.NavigationContext,
			Title:             e.Title,
			Poster:            e.Poster,
			ProgressTime:      e.ProgressTime,
			TotalTime:         e.TotalTime,
			LastUpdated:       e.LastUpdated,
			Rating:            e.Rating,
			Genres:            e.Genres,
			Plot:              e.Plot,
			Year:              e.Year,
			SeasonNumber:      e.SeasonNumber,
			EpisodeNumber:     e.EpisodeNumber,
			EpisodeNumbering:  gen.EpisodeNumbering(e.EpisodeNumbering),
		})
	}
	return &gen.ContinueWatchingResponse{Items: items}, nil
}

func (h *MediaHandler) ListPlugins(ctx context.Context, _ *gen.PluginListRequest) (*gen.PluginListResponse, error) {
	var plugins []*gen.PluginInfo

	luaMetas := engine.LuaPlugins.GetMeta()
	luaIDs := make([]string, 0, len(luaMetas))
	for _, mf := range luaMetas {
		if engine.LuaPlugins.Has(mf.ID) {
			luaIDs = append(luaIDs, mf.ID)
		}
	}
	// Single MGET instead of N individual Redis GETs.
	statusMap := engine.LuaPlugins.GetStatusBatch(luaIDs)
	reachability := engine.LuaPlugins.GetReachabilityBatch(luaIDs)

	// Resolve catalog lists — static from manifest or dynamic via catalog_list
	// entrypoint. In parallel: a plugin whose catalog_list doesn't answer makes
	// ResolveCatalogDefs wait catDefsWait, and one after another the home waited
	// that much per plugin (the client's deadline ran out with the server fine).
	// The Lua calls already run in their own goroutine, so this only overlaps
	// the waits: no extra load on the plugins.
	resolvedCatalogs := make(map[string][]engine.LuaCatalogDef, len(luaMetas))
	var defsMu sync.Mutex
	var wg sync.WaitGroup
	for _, mf := range luaMetas {
		if !engine.LuaPlugins.Has(mf.ID) {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			defs := engine.LuaPlugins.ResolveCatalogDefs(id)
			defsMu.Lock()
			resolvedCatalogs[id] = defs
			defsMu.Unlock()
		}(mf.ID)
	}
	wg.Wait()
	for id, defs := range resolvedCatalogs {
		rememberCatalogTTLs(id, defs)
	}

	// isKnownEmpty[key] means the last page-1 fetch returned 0 items.
	isKnownEmpty := buildEmptyCatalogSet(ctx, resolvedCatalogs)

	for _, mf := range luaMetas {
		if !engine.LuaPlugins.Has(mf.ID) {
			continue
		}
		if !engine.LuaPlugins.IsOperational(mf.ID) {
			continue
		}

		rs := statusMap[mf.ID]
		reach := reachability[mf.ID]

		liveRefreshable := false
		for _, t := range mf.Tasks {
			if t.LiveRefresh {
				liveRefreshable = true
				break
			}
		}

		needsConfig := false
		for _, f := range mf.Settings.Global {
			if f.Required && managers.Settings.GetString("lua:"+mf.ID+":global:"+f.ID, "") == "" {
				needsConfig = true
				break
			}
		}

		// Advertise search filters when the manifest declares the entrypoint.
		caps := append([]string(nil), mf.Exposes.Capabilities...)
		if mf.Entrypoints[engine.EPGetSearchFilters] != "" {
			caps = append(caps, "search_filters")
		}
		// Offline downloads: opted into by the manifest, and only when the server
		// can run them.
		if mf.Download.Enabled && downloads.M != nil && downloads.M.CanDownload(mf.ID) {
			caps = append(caps, "download")
		}

		pi := &gen.PluginInfo{
			PluginId:     mf.ID,
			Name:         mf.Name,
			Version:      mf.Version,
			IsReady:      !needsConfig && rs.Label != engine.StatusError,
			Capabilities: caps,
			StatusLabel:  rs.Label,
			StatusDetail: rs.Detail,
			NeedsConfig:  needsConfig,
			Reachable:    reach.Reachable,
			LastOkUnix:   reach.LastOkUnix,
		}
		for _, c := range resolvedCatalogs[mf.ID] {
			if c.AutoHideWhenEmpty && isKnownEmpty[managers.CatalogCountKey(mf.ID, c.ID)] {
				continue
			}
			pi.Catalogs = append(pi.Catalogs, &gen.CatalogDef{
				Id:                    c.ID,
				Name:                  c.Name,
				Type:                  c.Type,
				CacheTtlSeconds:       c.CacheTTLSeconds,
				SectionKind:           c.SectionKind,
				StyleHint:             c.StyleHint,
				LiveRefreshable:       liveRefreshable,
				CardLayout:            c.CardLayout,
				DisableHeroBackground: c.DisableHeroBackground,
			})
		}
		plugins = append(plugins, pi)
	}

	return &gen.PluginListResponse{Plugins: plugins}, nil
}

// buildEmptyCatalogSet returns the CatalogCountKeys whose last page-1 count
// is 0, in one MGET.
func buildEmptyCatalogSet(ctx context.Context, pluginCatalogs map[string][]engine.LuaCatalogDef) map[string]bool {
	if managers.Redis == nil {
		return nil
	}
	type entry struct{ key string }
	var entries []entry
	for pluginID, cats := range pluginCatalogs {
		for _, c := range cats {
			if c.AutoHideWhenEmpty {
				entries = append(entries, entry{managers.CatalogCountKey(pluginID, c.ID)})
			}
		}
	}
	if len(entries) == 0 {
		return nil
	}
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.key
	}
	mCtx, mCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer mCancel()
	vals, err := managers.Redis.MGet(mCtx, keys...)
	if err != nil {
		return nil
	}
	result := make(map[string]bool, len(vals))
	for i, v := range vals {
		if v == "0" {
			result[keys[i]] = true
		}
	}
	return result
}

// playbackInUseError is ResolveStream's refusal when the profile is playing
// on another device. ABORTED is reserved for this, so the client can offer
// "watch here" (take_over).
func playbackInUseError(holderDevice string) error {
	return status.Errorf(codes.Aborted, "questo profilo è già in riproduzione su %s", DeviceDisplayName(holderDevice))
}

// DeviceDisplayName is how a device is named to the user: «label», or a
// generic phrase.
func DeviceDisplayName(deviceID string) string {
	if l := deviceLabel(deviceID); l != "" {
		return "«" + l + "»"
	}
	return "un altro dispositivo"
}

// ReleasePlayback frees this device's hold on the profile's playback (the
// player closed).
func (h *MediaHandler) ReleasePlayback(ctx context.Context, _ *gen.ReleasePlaybackRequest) (*gen.ReleasePlaybackResponse, error) {
	deviceID, _ := ctx.Value(ctxKeyDeviceID{}).(string)
	if pid := profileIDFromCtx(ctx); pid != "" && managers.PlaybackLeases.ReleaseIfHolder(pid, deviceID) {
		log.Printf("[pileus/media] profilo %s: riproduzione rilasciata da %s", pid, deviceID)
	}
	return &gen.ReleasePlaybackResponse{Ok: true}, nil
}

func profileIDFromCtx(ctx context.Context) string {
	pid, _ := ctx.Value(ctxKeyProfileID{}).(string)
	return pid
}

// wrapInternal turns a backend error into a gRPC status the player can act
// on: gRPC statuses pass through; known errors map to a user-facing message
// and a code that says whether retrying makes sense.
// internalError logs err server-side and answers a generic Internal: DB
// and driver messages are no business of the client.
func internalError(op string, err error) error {
	log.Printf("[pileus] %s: %v", op, err)
	return status.Error(codes.Internal, "internal error")
}

func wrapInternal(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	var pe *engine.PluginError
	switch {
	case errors.As(err, &pe):
		// The plugin described the failure itself: pass its words through.
		return status.Error(codes.FailedPrecondition, pe.Msg)
	case errors.Is(err, engine.ErrPluginTimeout):
		return status.Error(codes.DeadlineExceeded, "La sorgente non ha risposto in tempo, riprova")
	case errors.Is(err, engine.ErrPluginBusy):
		return status.Error(codes.Unavailable, "Sorgente occupata, riprova tra poco")
	case errors.Is(err, engine.ErrPluginNotLoaded):
		return status.Error(codes.NotFound, "Plugin non disponibile")
	}
	// Lua runtime errors carry file:line and raw plugin output: logged only.
	log.Printf("[pileus] plugin error: %v", err)
	return status.Error(codes.Internal, "Errore della sorgente, riprova")
}

// canonicalHeaderKeys returns h with canonical keys ("cookie" → "Cookie").
// On a collision a non-empty value wins. nil for a nil map.
func canonicalHeaderKeys(h map[string]string) map[string]string {
	if h == nil {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		ck := http.CanonicalHeaderKey(k)
		if ex, ok := out[ck]; ok && ex != "" && v == "" {
			continue
		}
		out[ck] = v
	}
	return out
}
