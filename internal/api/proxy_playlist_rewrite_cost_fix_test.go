package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// costPlaylistBody is the playlist of the reported scenario: a two-hour film
// in 4.8s segments, so ~1500 lines of segment URLs, all on the same base.
func costPlaylistBody(n int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:5\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "#EXTINF:4.800,\nhttp://cdn.example.com/v/seg%05d.ts?tok=abcdefghij\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// serveRewritten runs ProxyPlaylist on body once, with the playlist pre-buffered
// in the warm cache (no upstream I/O) and returns the rewritten playlist.
func serveRewritten(t *testing.T, body, upstreamURL, query string) string {
	t.Helper()
	managers.Segments.Put(upstreamURL, []byte(body))
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet,
		core.AppendProxySig("http://box.local/proxy/playlist.m3u8?data="+b64url(upstreamURL)+"&"+query), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist status %d (%s)", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// The rewrite of a playlist must not pay a signature per line's URL: every URL
// of one playlist shares its query params, so parsing the query and minting the
// HMAC once per playlist (not once per line) is what the cost has to stay at.
// A 1500-segment playlist served from the warm cache — pure CPU work — is the
// worst case a player hits on every start and every live reload.
func TestProxyPlaylistRewriteCostIsNotPerLine(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	t.Cleanup(func() { core.SetProxySignKey(nil) })
	useLoopbackPlaylistClient(t)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)

	const segs = 1500
	body := costPlaylistBody(segs)
	upstreamURL := "http://cdn.example.com/v/index.m3u8"
	query := "origin=https%3A%2F%2Fcdn.example.com%2F&cookies=token%3Dabc&uid=profile-A"

	reqURL := core.AppendProxySig("http://box.local/proxy/playlist.m3u8?data=" + b64url(upstreamURL) + "&" + query)
	serveRewritten(t, body, upstreamURL, query) // warm up the paths

	run := func() {
		managers.Segments.Put(upstreamURL, []byte(body))
		rec := httptest.NewRecorder()
		ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("playlist status %d", rec.Code)
		}
	}
	// 18 allocations per line today, 34 before the fix: the bound sits between.
	const maxAllocsPerLine = 25
	if allocs := testing.AllocsPerRun(20, run); allocs/float64(segs) > maxAllocsPerLine {
		t.Fatalf("rewriting %d segment lines cost %.0f allocations (%.1f per line), want at most %d per line: "+
			"the playlist's signature is being minted per line instead of per playlist",
			segs, allocs, allocs/float64(segs), maxAllocsPerLine)
	}
}

// checkSignedLine asserts line is a signed /proxy URL for upstream absoluteURL:
// its signature verifies on its own endpoint (the way ProxySegment/ProxyPlaylist
// read it back) and data decodes to that URL.
func checkSignedLine(t *testing.T, line, wantData string) {
	t.Helper()
	u, err := url.Parse(line)
	if err != nil {
		t.Fatalf("unparseable rewritten URL %q: %v", line, err)
	}
	q := u.Query()
	if q.Get("sig") == "" || q.Get("exp") == "" {
		t.Fatalf("rewritten URL %q carries no exp/sig", line)
	}
	if !core.VerifyProxyURL(path.Base(u.Path), q) {
		t.Fatalf("rewritten URL does not verify on endpoint %s: %s", path.Base(u.Path), line)
	}
	if got := proxyB64Decode(q.Get("data")); got != wantData {
		t.Fatalf("data of %q is %q, want %q", line, got, wantData)
	}
}

// Whatever the rewrite signs, the segment/playlist handlers must still accept:
// the key, map and rendition endpoints, the uid, the egress pin and a master's
// variant URLs (which carry sid), with params whose values need query decoding.
func TestProxyPlaylistRewrittenURLsStillVerify(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	t.Cleanup(func() { core.SetProxySignKey(nil) })
	useLoopbackPlaylistClient(t)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)

	// Origin/cookies hold values a query parse decodes (%20 → space, + → space):
	// the signature has to cover the decoded values, as VerifyProxyURL reads them.
	const base = "http://cdn.example.com/v"
	body := strings.Join([]string{
		"#EXTM3U",
		`#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.com/k.key"`,
		`#EXT-X-MAP:URI="init.mp4"`,
		"#EXTINF:4.8,",
		"seg0.ts",
		"#EXTINF:4.8,",
		"rendition/ita.m3u8",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")
	query := "origin=" + b64url("https://cdn.example.com/referer?x=1") +
		"&cookies=" + b64url("token=abc%20def+more; other=1") +
		"&uid=profile-A"

	for _, line := range strings.Split(serveRewritten(t, body, base+"/index.m3u8", query), "\n") {
		if mm := reKeyURI.FindStringSubmatch(line); mm != nil { // a rewritten URI= tag
			m := mm[1]
			switch {
			case strings.HasPrefix(line, "#EXT-X-KEY"):
				checkSignedLine(t, m, "https://cdn.example.com/k.key")
			case strings.HasPrefix(line, "#EXT-X-MAP"):
				checkSignedLine(t, m, base+"/init.mp4")
			}
			continue
		}
		switch line {
		case "seg0.ts":
			checkSignedLine(t, line, base+"/seg0.ts")
		case "rendition/ita.m3u8":
			checkSignedLine(t, line, base+"/rendition/ita.m3u8")
		}
	}

	// A master's variants: every URL carries sid (signed) and its own vi.
	master := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720",
		"http://cdn.example.com/v/720.m3u8",
		"#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=1920x1080",
		"http://cdn.example.com/v/1080.m3u8",
		"",
	}, "\n")
	sid := b64url("plugid\x00sourceid")
	out := serveRewritten(t, master, base+"/master.m3u8", "origin=&cookies=&sid="+url.QueryEscape(sid))
	wantData := []string{base + "/720.m3u8", base + "/1080.m3u8"}
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "http") {
			continue
		}
		if n >= len(wantData) {
			t.Fatalf("more than %d variant URLs rewritten:\n%s", len(wantData), out)
		}
		checkSignedLine(t, line, wantData[n])
		q, _ := url.ParseQuery(strings.SplitN(line, "?", 2)[1])
		if q.Get("sid") != sid {
			t.Fatalf("variant URL %q lost sid", line)
		}
		if want := fmt.Sprint(n); q.Get("vi") != want {
			t.Fatalf("variant URL %q has vi=%q, want %q", line, q.Get("vi"), want)
		}
		n++
	}
	if n != len(wantData) {
		t.Fatalf("%d variant URLs rewritten, want %d:\n%s", n, len(wantData), out)
	}
}
