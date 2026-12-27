package api

import (
	"bytes"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// Live streams shared between players. Players of one live stream on the
// same upstream playlist (ResolveStream hands them the same link when the
// plugin allows it) are served from a single upstream flow:
//   - the media playlist is fetched upstream at most once per half target
//     duration, whoever asks;
//   - each upstream fetch of it pulls the newest segments into the warm
//     cache, so every player finds them in RAM.
// It runs on the players' own reloads: nobody watching, nothing fetched.

// liveTailSegs is how many of the newest segments are pulled per reload: a
// player starts about three segments from the live edge.
const liveTailSegs = 3

// liveSegTTL keeps a live segment in RAM: players a few seconds apart all
// get it, and nobody asks once the live edge has moved on.
const liveSegTTL = 60 * time.Second

var reTargetDuration = regexp.MustCompile(`#EXT-X-TARGETDURATION:\s*(\d+)`)

type livePlaylist struct {
	body  []byte
	until time.Time
}

var livePlaylists = struct {
	sync.Mutex
	m map[string]livePlaylist
}{m: map[string]livePlaylist{}}

// isLiveMediaPlaylist: segments and no end tag (a sliding window).
func isLiveMediaPlaylist(b []byte) bool {
	return bytes.Contains(b, []byte("#EXTINF")) && !bytes.Contains(b, []byte("#EXT-X-ENDLIST"))
}

// livePlaylistTTL is half the target duration, between 1 and 3 seconds: the
// HLS spec lets a player see the same playlist again and retry sooner.
func livePlaylistTTL(b []byte) time.Duration {
	ttl := time.Second
	if m := reTargetDuration.FindSubmatch(b); m != nil {
		if td, err := strconv.Atoi(string(m[1])); err == nil {
			ttl = time.Duration(td) * time.Second / 2
		}
	}
	return min(max(ttl, time.Second), 3*time.Second)
}

func livePlaylistGet(url string) ([]byte, bool) {
	livePlaylists.Lock()
	defer livePlaylists.Unlock()
	e, ok := livePlaylists.m[url]
	if !ok || time.Now().After(e.until) {
		return nil, false
	}
	return e.body, true
}

func livePlaylistPut(url string, body []byte) {
	now := time.Now()
	livePlaylists.Lock()
	defer livePlaylists.Unlock()
	for k, e := range livePlaylists.m {
		if now.After(e.until) {
			delete(livePlaylists.m, k)
		}
	}
	livePlaylists.m[url] = livePlaylist{body: body, until: now.Add(livePlaylistTTL(body))}
}

// liveGlobal caps the live segment fetches in flight across every stream.
var liveGlobal = make(chan struct{}, 6)

// liveBufferTail fetches the newest segments of a live playlist into the
// warm cache, skipping what is cached or already being fetched.
func liveBufferTail(l *raList) {
	segs := l.segs
	if len(segs) > liveTailSegs {
		segs = segs[len(segs)-liveTailSegs:]
	}
	for _, s := range segs {
		if managers.Segments.Has(s.url) {
			continue
		}
		select {
		case liveGlobal <- struct{}{}:
		default:
			return
		}
		// The flight is taken here, before the player gets the playlist: a player
		// asking first would lead the fetch itself, and what a lone player fetches
		// is streamed to it without being kept for the others.
		f, leader := joinSegFlight(s.url)
		if !leader {
			f.waiters.Add(-1)
			<-liveGlobal
			continue
		}
		core.SafeGo("proxy/live-buffer", func() {
			defer func() { <-liveGlobal }()
			readAheadLead(l, s, f)
		})
	}
}

// liveSyncSegs is how many target durations a player at home keeps from the
// live edge: the minimum HOLD-BACK the HLS spec allows.
const liveSyncSegs = 3

// liveSyncSegsTailnet is what a player reaching the server through the
// tailnet keeps instead, and liveHoldBackMax caps it in seconds.
const (
	liveSyncSegsTailnet = 6
	liveHoldBackMax     = 36
)

// liveTailnetV6 is the tailnet's IPv6 range: 100.64.0.0/10 alone misses it.
var liveTailnetV6 = func() *net.IPNet { _, n, _ := net.ParseCIDR("fd7a:115c:a1e0::/48"); return n }()

// fromTailnet reports whether the peer address is a tailnet device.
func fromTailnet(peer string) bool {
	ip := net.ParseIP(peer)
	return ip != nil && (setupCGNAT.Contains(ip) || liveTailnetV6.Contains(ip))
}

// liveHoldBackSegs: a peer outside the tailnet dials a local player, 3 target
// durations of margin are enough and every screen must steer to the same goal.
// A tailnet peer goes through a relay whose latency varies, and 3 segments of
// margin stall the stream there, so it gets 6 — but never past
// liveHoldBackMax seconds, or a long target duration would start it further
// back than the playlist's own window covers.
func liveHoldBackSegs(r *http.Request, td int) int {
	if !fromTailnet(realIP(r)) {
		return liveSyncSegs
	}
	td = max(td, 1)
	return max(min(liveSyncSegsTailnet, liveHoldBackMax/td), 1)
}

// liveSyncTags gives every player of a live stream the same distance from
// the live edge: EXT-X-START (where to start) and HOLD-BACK (the target the
// player steers back to after a stall, e.g. ExoPlayer adjusting its speed by
// a few percent). Without them each player picks its own and one that
// rebuffered stays behind for good: two screens in one house would hear the
// same goal seconds apart. Tags the upstream already sets are kept. The
// distance depends on the client (liveHoldBackSegs), so it is read from the
// request here, on the rewritten copy: the cached playlist is shared by every
// player of the stream and must not carry one client's margin.
func liveSyncTags(content []byte, r *http.Request) []string {
	m := reTargetDuration.FindSubmatch(content)
	if m == nil {
		return nil
	}
	td, err := strconv.Atoi(string(m[1]))
	if err != nil || td <= 0 {
		return nil
	}
	off := liveHoldBackSegs(r, td) * td
	var tags []string
	if !bytes.Contains(content, []byte("#EXT-X-START")) {
		tags = append(tags, "#EXT-X-START:TIME-OFFSET=-"+strconv.Itoa(off)+",PRECISE=YES")
	}
	if !bytes.Contains(content, []byte("#EXT-X-SERVER-CONTROL")) {
		tags = append(tags, "#EXT-X-SERVER-CONTROL:HOLD-BACK="+strconv.Itoa(off))
	}
	return tags
}

// insertAfterHeader puts tags right after #EXTM3U (or first, without it).
func insertAfterHeader(lines, tags []string) []string {
	if len(tags) == 0 {
		return lines
	}
	at := 0
	if len(lines) > 0 && strings.HasPrefix(lines[0], "#EXTM3U") {
		at = 1
	}
	out := make([]string, 0, len(lines)+len(tags))
	out = append(out, lines[:at]...)
	out = append(out, tags...)
	return append(out, lines[at:]...)
}
