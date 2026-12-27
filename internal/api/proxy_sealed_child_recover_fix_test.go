package api

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/engine"
)

// loadSealedPlugin registers a plugin whose manifest declares
// playlist.sealed_uris, so ProxyPlaylist picks up its seal rule.
func loadSealedPlugin(t *testing.T) string {
	t.Helper()
	const id = "t.sealfrag"
	dir := t.TempDir()
	manifest := "id: " + id + "\nname: Seal\ndirect_egress: true\nentrypoints:\n  resolve: resolve\n" +
		"playlist:\n  sealed_uris:\n    cipher: aes-128-ctr\n    counter: media_sequence\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte("function resolve() return {} end"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
	if engine.LuaPlugins.PlaylistSeal(id) == nil {
		t.Fatal("manifest playlist.sealed_uris non caricata")
	}
	return id
}

// sealFragment is the "#mpk=" fragment a plugin's resolve appends to a
// playlist URL to carry the per-stream key.
func sealFragment(key []byte) string {
	return "#mpk=" + base64.RawURLEncoding.EncodeToString(key)
}

// sealedMediaPlaylist is a media playlist whose segment lines are the
// aes-128-ctr ciphertext of the given URLs (media_sequence counter), which is
// what a plugin with playlist.sealed_uris serves upstream.
func sealedMediaPlaylist(t *testing.T, key []byte, seq uint64, plain []string) string {
	t.Helper()
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:" + strconv.FormatUint(seq, 10) + "\n")
	for i, p := range plain {
		iv := make([]byte, aes.BlockSize)
		binary.BigEndian.PutUint64(iv[8:], seq+uint64(i))
		ct := make([]byte, len(p))
		cipher.NewCTR(blk, iv).XORKeyStream(ct, []byte(p))
		b.WriteString("#EXTINF:4,\n" + base64.RawURLEncoding.EncodeToString(ct) + "\n")
	}
	return b.String()
}

// forgetSealedCaches drops what a previous run of the same test left behind,
// so every run re-enters the recovery path instead of following a remap.
func forgetSealedCaches(t *testing.T, remapKeys, liveKeys []string) {
	t.Helper()
	drop := func() {
		playlistRemapsMu.Lock()
		for _, k := range remapKeys {
			delete(playlistRemaps, k)
		}
		playlistRemapsMu.Unlock()
		livePlaylists.Lock()
		for _, k := range liveKeys {
			delete(livePlaylists.m, k)
		}
		livePlaylists.Unlock()
	}
	drop()
	t.Cleanup(drop)
}

// A sealed stream whose variant token expired: the recovery re-resolves to a
// fresh master whose URL carries a new "#mpk=" key, and the child it picks up
// must keep that fragment. Without it ProxyPlaylist has no key, serves the
// variant's ciphertext lines as segment URLs and playback breaks.
func TestProxyPlaylist_SealedChildRecoveryKeepsSealFragment(t *testing.T) {
	core.SetProxySignKey([]byte("sealed-child-test"))
	defer core.SetProxySignKey(nil)
	useLoopbackPlaylistClient(t)
	plugin := loadSealedPlugin(t)

	const variant = 1 // vi of high/index.m3u8 in the fresh master below
	key := []byte("0123456789abcdef")
	frag := sealFragment(key)
	newMaster := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nlow/index.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=3000000\nhigh/index.m3u8\n"
	sealedVariant := sealedMediaPlaylist(t, key, 7, []string{"/new/high/seg7.ts"})

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old/high/index.m3u8":
			http.Error(w, "token expired", http.StatusForbidden)
		case "/new/master.m3u8":
			io.WriteString(w, newMaster)
		case "/new/high/index.m3u8":
			io.WriteString(w, sealedVariant)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	want := up.URL + "/new/high/seg7.ts"

	sid := b64url(plugin + "\x00sealed-child-" + t.Name())
	reResolveMu.Lock()
	reResolveCache[sid+"\x00"] = &reResolveEntry{at: time.Now(), url: up.URL + "/new/master.m3u8" + frag, headers: map[string]string{"Cookie": "tok=2"}}
	reResolveMu.Unlock()
	defer func() { reResolveMu.Lock(); delete(reResolveCache, sid+"\x00"); reResolveMu.Unlock() }()

	newChild := up.URL + "/new/high/index.m3u8" + frag
	forgetSealedCaches(t, []string{up.URL + "/old/high/index.m3u8"},
		[]string{newChild, up.URL + "/new/high/index.m3u8"})

	// The player's own child URL: the proxy gave it the old key's fragment too.
	childURL := signedPlaylistURL(up.URL+"/old/high/index.m3u8"+frag,
		"&sid="+sid+"&vi="+strconv.Itoa(variant))
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, childURL, nil))
		if rec.Code != 200 {
			t.Fatalf("reload %d: status %d body %q", i, rec.Code, rec.Body.String())
		}
		segs := childURLs(t, rec.Body.String())
		if len(segs) != 1 {
			t.Fatalf("reload %d: %d segment lines, want 1:\n%s", i, len(segs), rec.Body.String())
		}
		if got := proxyB64Decode(segs[0].Query().Get("data")); got != want {
			t.Errorf("reload %d: segment proxied as %s, want %s — recovery lost the #mpk= key, "+
				"the ciphertext went to the player", i, got, want)
		}
	}
}

// Control: the top-level recovery keeps the fragment it re-resolved with, so a
// sealed top-level playlist is still unsealed after an in-place recovery.
func TestProxyPlaylist_SealedTopRecoveryKeepsSealFragment(t *testing.T) {
	core.SetProxySignKey([]byte("sealed-top-test"))
	defer core.SetProxySignKey(nil)
	useLoopbackPlaylistClient(t)
	plugin := loadSealedPlugin(t)

	key := []byte("0123456789abcdef")
	frag := sealFragment(key)
	sealedTop := sealedMediaPlaylist(t, key, 3, []string{"/live/seg3.ts"})

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live/index.m3u8" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("t") == "old" {
			http.Error(w, "token expired", http.StatusForbidden)
			return
		}
		io.WriteString(w, sealedTop)
	}))
	defer up.Close()
	want := up.URL + "/live/seg3.ts"

	sid := b64url(plugin + "\x00sealed-top-" + t.Name())
	reResolveMu.Lock()
	reResolveCache[sid+"\x00"] = &reResolveEntry{at: time.Now(), url: up.URL + "/live/index.m3u8?t=new" + frag}
	reResolveMu.Unlock()
	defer func() { reResolveMu.Lock(); delete(reResolveCache, sid+"\x00"); reResolveMu.Unlock() }()

	origURL := up.URL + "/live/index.m3u8?t=old"
	forgetSealedCaches(t, []string{topRemapKey(origURL, "", "")},
		[]string{up.URL + "/live/index.m3u8?t=new" + frag, up.URL + "/live/index.m3u8?t=new"})

	topURL := signedPlaylistURL(origURL, "&sid="+sid)
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, topURL, nil))
	if rec.Code != 200 {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	segs := childURLs(t, rec.Body.String())
	if len(segs) != 1 {
		t.Fatalf("%d segment lines, want 1:\n%s", len(segs), rec.Body.String())
	}
	if got := proxyB64Decode(segs[0].Query().Get("data")); got != want {
		t.Errorf("segment proxied as %s, want %s", got, want)
	}
}
