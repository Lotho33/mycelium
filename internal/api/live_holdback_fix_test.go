package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// seedTail puts the playlist's segments in the warm cache: liveBufferTail
// skips what is already there, so the test starts no read-ahead goroutine
// that would outlive it and keep reading the globals other tests swap.
func seedTail(upURL string, n int) {
	for i := 0; i < n; i++ {
		managers.Segments.Put(upURL+"/v/seg"+strconv.Itoa(i)+".ts", fakeTS(20))
	}
}

// liveHoldBackUpstream serves a live media playlist with the given target
// duration and counts the fetches: the tailnet margin must not cost a second
// upstream round trip.
func liveHoldBackUpstream(t *testing.T, td int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			hits.Add(1)
			var b strings.Builder
			fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n", td)
			for i := 0; i < 6; i++ {
				fmt.Fprintf(&b, "#EXTINF:%d,\nseg%d.ts\n", td, i)
			}
			w.Write([]byte(b.String()))
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.Write(fakeTS(20))
	}))
	t.Cleanup(up.Close)
	return up, &hits
}

func holdBackBody(t *testing.T, plURL, remote string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, plURL, nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d\n%s", remote, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// A tailnet peer dials through a relay with variable latency: it needs twice
// the margin of a screen at home. The margin depends on the client, so it is
// added per request, after the playlist is shared with the other players:
// the same cached copy must give every client its own tags.
func TestLiveHoldBack_IsPerClient(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	t.Cleanup(func() { core.SetProxySignKey(nil) })
	useLoopbackPlaylistClient(t)
	useLoopbackSegmentClient(t)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)
	livePlaylists.Lock()
	livePlaylists.m = map[string]livePlaylist{}
	livePlaylists.Unlock()

	up, hits := liveHoldBackUpstream(t, 6)
	seedTail(up.URL, 6)
	plURL := signedPlaylistURL(up.URL+"/v/live.m3u8", "")

	// Tailnet over IPv4 (100.64.0.0/10): 6 target durations = 36 s.
	if body := holdBackBody(t, plURL, "100.101.102.103:5555"); !strings.HasPrefix(body,
		"#EXTM3U\n#EXT-X-START:TIME-OFFSET=-36,PRECISE=YES\n#EXT-X-SERVER-CONTROL:HOLD-BACK=36\n") {
		t.Fatalf("tailnet v4 playlist:\n%s", body)
	}
	// Tailnet over IPv6 (fd7a:115c:a1e0::/48): same.
	if body := holdBackBody(t, plURL, "[fd7a:115c:a1e0::1]:5555"); !strings.HasPrefix(body,
		"#EXTM3U\n#EXT-X-START:TIME-OFFSET=-36,PRECISE=YES\n#EXT-X-SERVER-CONTROL:HOLD-BACK=36\n") {
		t.Fatalf("tailnet v6 playlist:\n%s", body)
	}
	// At home the sync between screens must not change: 3 target durations.
	// Both of these come from the playlist the tailnet players just cached.
	body := holdBackBody(t, plURL, "10.0.0.50:5555")
	if !strings.HasPrefix(body, "#EXTM3U\n#EXT-X-START:TIME-OFFSET=-18,PRECISE=YES\n#EXT-X-SERVER-CONTROL:HOLD-BACK=18\n") {
		t.Fatalf("home playlist:\n%s", body)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("live playlist fetched upstream %d times, want 1", n)
	}
}

// Tags the upstream sets itself stay untouched, whatever the client.
func TestLiveHoldBack_KeepsUpstreamTags(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	t.Cleanup(func() { core.SetProxySignKey(nil) })
	useLoopbackPlaylistClient(t)
	useLoopbackSegmentClient(t)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)
	livePlaylists.Lock()
	livePlaylists.m = map[string]livePlaylist{}
	livePlaylists.Unlock()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-START:TIME-OFFSET=-9,PRECISE=YES\n" +
			"#EXT-X-SERVER-CONTROL:CAN-SKIP-UNTIL=12,CAN-BLOCK-RELOAD=YES,HOLD-BACK=24\n#EXTINF:6,\nseg0.ts\n"))
	}))
	defer up.Close()
	seedTail(up.URL, 1)

	req := httptest.NewRequest(http.MethodGet, signedPlaylistURL(up.URL+"/v/live.m3u8", ""), nil)
	req.RemoteAddr = "100.101.102.103:5555"
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d\n%s", rec.Code, rec.Body.String())
	}
	// Only the tag lines: the proxied URIs are base64 and could hold any digits.
	var starts, controls []string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		switch {
		case strings.HasPrefix(line, "#EXT-X-START"):
			starts = append(starts, line)
		case strings.HasPrefix(line, "#EXT-X-SERVER-CONTROL"):
			controls = append(controls, line)
		}
	}
	if len(starts) != 1 || starts[0] != "#EXT-X-START:TIME-OFFSET=-9,PRECISE=YES" {
		t.Fatalf("EXT-X-START = %v, body:\n%s", starts, rec.Body.String())
	}
	if len(controls) != 1 || !strings.Contains(controls[0], "HOLD-BACK=24") {
		t.Fatalf("EXT-X-SERVER-CONTROL = %v, body:\n%s", controls, rec.Body.String())
	}
}

// The 36 s ceiling: with a long target duration 6 segments would push the
// start further back than the ceiling allows, so fewer segments are used.
// A home client is not capped at all.
func TestLiveHoldBack_Cap(t *testing.T) {
	remote := func(ip string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = ip
		return r
	}
	body := "#EXTM3U\n#EXT-X-TARGETDURATION:20\n#EXTINF:20,\na.ts\n"

	tags := liveSyncTags([]byte(body), remote("100.101.102.103:5555"))
	if len(tags) != 2 || tags[0] != "#EXT-X-START:TIME-OFFSET=-20,PRECISE=YES" || tags[1] != "#EXT-X-SERVER-CONTROL:HOLD-BACK=20" {
		t.Fatalf("tailnet, td=20: %v", tags)
	}
	tags = liveSyncTags([]byte(body), remote("10.0.0.50:5555"))
	if len(tags) != 2 || tags[1] != "#EXT-X-SERVER-CONTROL:HOLD-BACK=60" {
		t.Fatalf("home, td=20: %v", tags)
	}
	// 36 s is exactly 6 segments at the usual target duration.
	tags = liveSyncTags([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\na.ts\n"), remote("[fd7a:115c:a1e0::1]:5555"))
	if len(tags) != 2 || tags[1] != "#EXT-X-SERVER-CONTROL:HOLD-BACK=36" {
		t.Fatalf("tailnet, td=6: %v", tags)
	}
	if tags := liveSyncTags([]byte("#EXTM3U\n#EXTINF:6,\na.ts\n"), remote("10.0.0.50:5555")); tags != nil {
		t.Fatalf("no target duration: %v", tags)
	}
}
