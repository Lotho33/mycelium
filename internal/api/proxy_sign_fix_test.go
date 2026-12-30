package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// smuggledPlaylistURL re-signs nothing: it takes the query of a signed playlist
// URL and drops xsub, appending "\nxsub=<x>" to the param `into` (or shifts the
// params as `shift` does). The signed bytes stay the same only while the
// canonical input joins fields with an unescaped '\n'.
func smuggledPlaylistURL(t *testing.T, signed string, mutate func(q url.Values)) string {
	t.Helper()
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed: %v", err)
	}
	q := u.Query()
	q.Del("xsub")
	mutate(q)
	u.RawQuery = q.Encode()
	return u.String()
}

// A revoked device keeps its signed playlist URL: appending "\nxsub=…" to uid
// (and dropping xsub) must not make claimProxySession miss the revoked token,
// or the 403 turns into 200 and the device is handed 48h of fresh segment URLs.
func TestProxyPlaylist_XsubSmugglingBypassesRevocation(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sign-fix-api"))
	defer core.SetProxySignKey(nil)
	useLoopbackPlaylistClient(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\ns0.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer up.Close()

	profile := "prof-" + t.Name()
	token := "tok-" + t.Name()
	managers.Sessions.Register(token, &managers.StreamSession{UserID: profile, ProfileID: profile, DeviceID: "revoked-dev"})
	managers.Sessions.RevokeDevice("revoked-dev")
	if !managers.Sessions.Revoked(token) {
		t.Fatal("token not revoked — test would prove nothing")
	}

	x := core.EncodeExtSubs([]core.ExtSubtitle{{URL: "https://s/it.srt", Lang: "it"}})
	signed := core.AppendProxySig("http://box.local/proxy/playlist.m3u8?data=" + b64url(up.URL+"/revoked.m3u8") +
		"&origin=&cookies=&xhdr=aGVhZGVy&vpn=0&uid=" + token + "&xsub=" + x)

	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, signed, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("revoked device: status %d, want 403", rec.Code)
	}

	smuggled := smuggledPlaylistURL(t, signed, func(q url.Values) {
		q.Set("uid", token+"\nxsub="+x)
	})
	rec = httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, smuggled, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("revoked device with \"\\nxsub=…\" appended to uid: status %d, want 403 (body: %q)", rec.Code, rec.Body.String())
	}
}

// Same boundary shift against the egress pin: a playlist pinned to a VPN egress
// (vpn=1) must not be servable with vpn != "1" under the same signature, or the
// fetch leaves the box direct instead of through the operator's egress.
func TestProxyPlaylist_XsubSmugglingBypassesEgressPin(t *testing.T) {
	core.SetProxySignKey([]byte("proxy-sign-fix-api"))
	defer core.SetProxySignKey(nil)
	useLoopbackPlaylistClient(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\ns0.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer up.Close()

	token := "tok-" + t.Name()
	signed := core.AppendProxySig("http://box.local/proxy/playlist.m3u8?data=" + b64url(up.URL+"/pinned.m3u8") +
		"&origin=&cookies=&xhdr=aGVhZGVy&vpn=1&egr=exit-eu&sid=c2lk&uid=" + token +
		"&xsub=" + core.EncodeExtSubs([]core.ExtSubtitle{{URL: "https://s/it.srt", Lang: "it"}}))

	// Baseline: pinned to an egress that is not available → fails closed.
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, signed, nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("vpn-pinned request: status %d, want 502 (body: %q)", rec.Code, rec.Body.String())
	}

	smuggled := smuggledPlaylistURL(t, signed, func(q url.Values) {
		q.Set("xhdr", "aGVhZGVy\n1")
		q.Set("vpn", "exit-eu")
		q.Set("egr", "c2lk")
		q.Set("sid", token)
		q.Set("uid", "xsub="+core.EncodeExtSubs([]core.ExtSubtitle{{URL: "https://s/it.srt", Lang: "it"}}))
	})
	if got := httptest.NewRequest(http.MethodGet, smuggled, nil).URL.Query().Get("vpn"); got == "1" {
		t.Fatalf("test setup lost the vpn != \"1\" property (vpn=%q)", got)
	}
	rec = httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, smuggled, nil))
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "/proxy/") {
		t.Fatalf("vpn pin bypassed: the shifted request was served direct (status %d)", rec.Code)
	}
}
