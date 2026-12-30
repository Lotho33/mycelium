package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// raTwoRenditionUpstream serves two VOD media playlists of the same stream with
// disjoint segment URLs (a video and an audio rendition) and their segments.
type raTwoRenditionUpstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newRARenditions(t *testing.T) *raTwoRenditionUpstream {
	t.Helper()
	ts := fakeTS(20)
	u := &raTwoRenditionUpstream{hits: map[string]int{}}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:10\n")
			for i := 0; i < 8; i++ {
				fmt.Fprintf(&b, "#EXTINF:10,\nseg%d.ts\n", i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			w.Write([]byte(b.String()))
			return
		}
		u.mu.Lock()
		u.hits[r.URL.Path]++
		u.mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		w.Write(ts)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *raTwoRenditionUpstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[path]
}

func (u *raTwoRenditionUpstream) playlist(rendition string) string {
	return u.srv.URL + "/v/" + rendition + "/index.m3u8"
}

func (u *raTwoRenditionUpstream) seg(rendition string, i int) string {
	return fmt.Sprintf("%s/v/%s/seg%d.ts", u.srv.URL, rendition, i)
}

// setupRARenditions primes the proxy for a two-rendition stream and empties the
// read-ahead table, which outlives a single test.
func setupRARenditions(t *testing.T) *raTwoRenditionUpstream {
	t.Helper()
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	t.Cleanup(func() { core.SetProxySignKey(nil) })
	useLoopbackPlaylistClient(t)
	useLoopbackSegmentClient(t)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)
	resetReadAhead(t)
	return newRARenditions(t)
}

func resetReadAhead(t *testing.T) {
	t.Helper()
	clearReadAhead()
	t.Cleanup(clearReadAhead)
}

func clearReadAhead() {
	raMu.Lock()
	raByURL = map[string]raPos{}
	raLists = nil
	raMu.Unlock()
}

// serveRAPlaylist runs one real ProxyPlaylist for an upstream playlist URL, the
// way the player's own request does.
func serveRAPlaylist(t *testing.T, upstreamURL string) {
	t.Helper()
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, core.AppendProxySig("http://box.local/proxy/playlist.m3u8?data="+b64url(upstreamURL)+"&origin=&cookies=&vpn=0"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist status %d for %s", rec.Code, upstreamURL)
	}
}

func raState() (lists int, distinct int, firstURLs map[string]bool) {
	raMu.Lock()
	defer raMu.Unlock()
	firstURLs = map[string]bool{}
	for _, l := range raLists {
		if len(l.segs) == 0 {
			continue
		}
		firstURLs[l.segs[0].url] = true
	}
	return len(raLists), len(firstURLs), firstURLs
}

// raKnows reports whether segURL is still in the read-ahead table.
func raKnows(segURL string) bool {
	raMu.Lock()
	defer raMu.Unlock()
	_, ok := raByURL[segURL]
	return ok
}

// A VOD playlist served again (a reload: another device, a seek, a retry) is the
// same playlist, so it must not take a second slot in raLists: 32 reloads of the
// video rendition used to evict the audio rendition's entries and turn its
// read-ahead off for the rest of the process.
func TestReadAhead_ReloadOfOneRenditionKeepsTheOther(t *testing.T) {
	u := setupRARenditions(t)

	serveRAPlaylist(t, u.playlist("video"))
	serveRAPlaylist(t, u.playlist("audio"))
	lists, distinct, _ := raState()
	if lists != 2 || distinct != 2 {
		t.Fatalf("after one playlist per rendition: raLists=%d distinct=%d; want 2 and 2", lists, distinct)
	}
	if !raKnows(u.seg("audio", 0)) {
		t.Fatalf("audio seg0 not registered")
	}

	for i := 0; i < raMaxLists; i++ {
		serveRAPlaylist(t, u.playlist("video"))
	}
	lists, distinct, firstURLs := raState()
	if !raKnows(u.seg("audio", 0)) {
		t.Fatalf("audio seg0 lost from raByURL after %d video reloads: its read-ahead is off", raMaxLists)
	}
	if lists != 2 || distinct != 2 || !firstURLs[u.seg("audio", 0)] {
		t.Fatalf("after %d video reloads: raLists=%d distinct=%d; want 2 and 2", raMaxLists, lists, distinct)
	}

	// And the read-ahead still runs for it: a player asking for audio seg0 pulls
	// audio seg1 into the warm cache.
	ProxySegment(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, signedSegmentURL(u.seg("audio", 0)), nil))
	waitCached(t, u.seg("audio", 1))
	if u.count("/v/audio/seg1.ts") == 0 {
		t.Fatalf("audio seg1 never fetched upstream")
	}
}

// Registering the same playlist twice keeps one entry, and the entries point at
// the newest copy (its origin/cookies are the ones a reload carries).
func TestReadAhead_RegisterReloadKeepsOneEntryPerPlaylist(t *testing.T) {
	resetReadAhead(t)
	segs := []raSeg{{url: "https://cdn.test/a/seg0.ts", dur: 10}, {url: "https://cdn.test/a/seg1.ts", dur: 10}}
	first := &raList{segs: segs, origin: "https://old.test"}
	second := &raList{segs: segs, origin: "https://new.test"}

	readAheadRegister(first)
	readAheadRegister(second)

	lists, distinct, _ := raState()
	if lists != 1 || distinct != 1 {
		t.Fatalf("raLists=%d distinct=%d; want 1 and 1", lists, distinct)
	}
	raMu.Lock()
	pos := raByURL[segs[1].url]
	raMu.Unlock()
	if pos.list != second {
		t.Fatalf("raByURL still points at the stale copy (origin %s)", pos.list.origin)
	}
}

// A rendition whose segments changed upstream is registered as a new playlist,
// and the entries of the old copy are dropped with it.
func TestReadAhead_RegisterChangedSegmentsDropsTheOldCopy(t *testing.T) {
	resetReadAhead(t)
	old := &raList{segs: []raSeg{{url: "https://cdn.test/b/seg0.ts", dur: 10}}}
	changed := &raList{segs: []raSeg{{url: "https://cdn.test/b/seg0.ts", dur: 6}, {url: "https://cdn.test/b/seg1.ts", dur: 6}}}

	readAheadRegister(old)
	readAheadRegister(changed)

	lists, _, _ := raState()
	if lists != 1 {
		t.Fatalf("raLists=%d; want 1", lists)
	}
	if raKnows("https://cdn.test/b/seg0.ts") == false {
		t.Fatalf("seg0 lost from raByURL")
	}
	raMu.Lock()
	pos := raByURL["https://cdn.test/b/seg0.ts"]
	raMu.Unlock()
	if pos.list != changed || pos.idx != 0 {
		t.Fatalf("raByURL points at %+v; want the new copy", pos)
	}
}
