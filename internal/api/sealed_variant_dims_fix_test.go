package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// A sealed stream's master URL carries "#mpk=<key>", and the pre-buffer names
// the variant with that fragment. ProxyPlaylist rewrites the master without it,
// so the dimensions the pre-buffer measured must be found under one key either
// way, or RESOLUTION is never corrected on an encrypted stream.
func TestSealedPlaylist_PrefetchDimsFoundByProxyPlaylist(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	defer core.SetProxySignKey(nil)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)
	useLoopbackPlaylistClient(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4500000,RESOLUTION=1920x1080\nhi/media.m3u8\n"))
	})
	mux.HandleFunc("/hi/media.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg0.ts\n#EXTINF:4,\nseg1.ts\n#EXT-X-ENDLIST\n"))
	})
	mux.HandleFunc("/hi/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/MP2T")
		w.Write(readTestdata(t, "1440.ts"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	f := &fakeUpstream{srv: srv}
	withFakeClients(t, f)

	seal := core.PlaylistSeal{Cipher: core.SealCipherAES128CTR, Counter: core.SealCounterMediaSeq}
	masterURL := srv.URL + "/master.m3u8#mpk=" + prebufB64("0123456789abcdef")
	res := prefetchHLSHead(t.Context(), masterURL, managers.PrefetchOptions{MaxSegments: 2, Seal: &seal}, nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	// The pre-buffer measured the variant from its first segment.
	w, h, ok := lookupVariantDims(srv.URL + "/hi/media.m3u8" + core.PlaylistSealFragment(masterURL))
	if !ok || w != 1920 || h != 1440 {
		t.Fatalf("pre-buffer measured %dx%d ok=%v, want 1920x1440", w, h, ok)
	}

	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, core.AppendProxySig("http://box.local/proxy/playlist.m3u8?data="+b64url(masterURL)+"&origin=&cookies=&vpn=0"), nil))
	body := rec.Body.String()
	if !strings.Contains(body, "BANDWIDTH=4500000,RESOLUTION=1920x1440") {
		t.Fatalf("sealed master not corrected:\n%s", body)
	}
}
