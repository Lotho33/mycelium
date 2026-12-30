package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc"

	"mycelium/internal/core"
	"mycelium/internal/engine"
	"mycelium/internal/managers"
	"mycelium/internal/pileus"
)

// resolveSink is the gRPC stream of one ResolveStream call.
type resolveSink struct {
	grpc.ServerStream
	ctx context.Context
	mu  sync.Mutex
	url string
}

func (s *resolveSink) Context() context.Context { return s.ctx }

func (s *resolveSink) Send(ev *gen.ResolveStreamEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := ev.GetResult(); r != nil {
		s.url = r.ResolvedUrl
	}
	return nil
}

// liveSite is a site whose every resolve gives another token, found in the
// playlist and segment URLs alike: only players on the same link can share a
// segment. It counts the requests per segment, whatever their token.
type liveSite struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newLiveSite(t *testing.T) *liveSite {
	t.Helper()
	s := &liveSite{hits: map[string]int{}}
	ts := fakeTS(20)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := 0; i < 3; i++ {
				fmt.Fprintf(&b, "#EXTINF:6,\nseg%d.ts?t=%s\n", i, url.QueryEscape(r.URL.Query().Get("t")))
			}
			_, _ = w.Write([]byte(b.String()))
			return
		}
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(ts)
	}))
	t.Cleanup(s.Close)
	return s
}

// loadLivePlugin loads a plugin whose links carry a token of their own; pre is
// Lua run at the start of its resolve.
func loadLivePlugin(t *testing.T, id, manifestExtra, pre, base string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\npool_size: 3\n" + manifestExtra +
		"entrypoints:\n  resolve: resolve_stream\n"
	// A token never given before: the state it runs on and how many it gave.
	// The table stays referenced, or its address could come back in another state.
	src := `local anchor, given = {}, 0
	function resolve_stream(args)
		` + pre + `
		mycelium.sleep(150)
		given = given + 1
		local token = string.gsub(tostring(anchor), "%W", "") .. "n" .. given
		return { url = "` + base + `/v/live.m3u8?t=" .. token, is_live = args.stream_id ~= "film" }
	end`
	for name, body := range map[string]string{"manifest.yaml": manifest, "init.lua": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
}

// playAs resolves pluginID/streamID as a device of its own with profile.
func playAs(t *testing.T, pluginID, streamID, profile string) string {
	t.Helper()
	return playOn(t, pluginID, streamID, pileus.Viewer{ProfileID: profile})
}

// playOn is playAs on v's device.
func playOn(t *testing.T, pluginID, streamID string, v pileus.Viewer) string {
	t.Helper()
	profile := v.ProfileID
	device := "dev-" + profile
	t.Cleanup(func() {
		managers.PlaybackLeases.Release(profile)
		managers.Sessions.RevokeDevice(device)
	})
	sink := &resolveSink{ctx: v.Context(pileus.ContextForCaller(context.Background(), device, profile))}
	if err := (&pileus.MediaHandler{}).ResolveStream(&gen.ResolveRequest{PluginId: pluginID, StreamId: streamID}, sink); err != nil {
		t.Errorf("ResolveStream as %s: %v", profile, err)
	}
	return sink.url
}

// watch reads the playlist behind playURL and every segment in it, as a player.
func watch(t *testing.T, playURL string) {
	t.Helper()
	rec := httptest.NewRecorder()
	ProxyPlaylist(rec, httptest.NewRequest(http.MethodGet, playURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist: %d %s", rec.Code, rec.Body.String())
	}
	n := 0
	for _, l := range strings.Split(rec.Body.String(), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "/") {
			l = "http://box.local" + l
		}
		seg := httptest.NewRecorder()
		ProxySegment(seg, httptest.NewRequest(http.MethodGet, l, nil))
		if seg.Code != http.StatusOK || seg.Body.Len() == 0 {
			t.Fatalf("segment %s: %d", l, seg.Code)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("%d segments, want 3:\n%s", n, rec.Body.String())
	}
}

func upstreamOf(t *testing.T, playURL string) string {
	t.Helper()
	u, err := url.Parse(playURL)
	if err != nil {
		t.Fatal(err)
	}
	return proxyB64Decode(u.Query().Get("data"))
}

func liveShareEnv(t *testing.T) {
	t.Helper()
	core.SetProxySignKey([]byte("proxy-sig-test-master"))
	t.Cleanup(func() { core.SetProxySignKey(nil) })
	useLoopbackPlaylistClient(t)
	useLoopbackSegmentClient(t)
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)
	// The cooldown between two renewals outlives a test (go test -count).
	reResolveMu.Lock()
	reResolveCache = map[string]*reResolveEntry{}
	reResolveMu.Unlock()
}

// Two devices on the same live are two profiles, since a profile plays on one
// device at a time. The site must still see one download: a link per profile
// doubled the traffic of every live watched on two screens.
func TestFixLive_TwoProfilesOneDownload(t *testing.T) {
	const secret = `local _ = mycelium.context.get_secret("cookie")`
	for _, tc := range []struct {
		name, id, manifest, pre, stream string
		together                        bool
		want                            int
	}{
		{name: "one after the other", id: "t.live1", stream: "ch", want: 1},
		{name: "at the same moment", id: "t.live2", stream: "ch", together: true, want: 1},
		{name: "link got with the profile's login", id: "t.live3", pre: secret, stream: "ch", want: 2},
		{name: "same, at the same moment", id: "t.live4", pre: secret, stream: "ch", together: true, want: 2},
		{name: "link tied to the profile id", id: "t.live5", pre: `local _ = mycelium.context.get_profile_id()`, stream: "ch", want: 2},
		{name: "share_live off", id: "t.live6", manifest: "share_live: false\n", stream: "ch", together: true, want: 2},
		{name: "film", id: "t.live7", stream: "film", want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveShareEnv(t)
			site := newLiveSite(t)
			loadLivePlugin(t, tc.id, tc.manifest, tc.pre, site.URL)
			profiles := []string{tc.id + "-anna", tc.id + "-luca"}
			urls := make([]string, 2)
			if tc.together {
				var wg sync.WaitGroup
				for i, p := range profiles {
					wg.Add(1)
					go func() { defer wg.Done(); urls[i] = playAs(t, tc.id, tc.stream, p) }()
				}
				wg.Wait()
			} else {
				for i, p := range profiles {
					urls[i] = playAs(t, tc.id, tc.stream, p)
				}
			}
			if t.Failed() {
				t.FailNow()
			}
			if tc.want == 2 {
				// The site's requests are only comparable for a live; what counts
				// here is that each profile is on its own link.
				if a, b := upstreamOf(t, urls[0]), upstreamOf(t, urls[1]); a == b {
					t.Fatalf("two profiles on one link: %s", a)
				}
				return
			}
			watch(t, urls[0])
			watch(t, urls[1])
			site.mu.Lock()
			defer site.mu.Unlock()
			if len(site.hits) != 3 {
				t.Fatalf("segments asked: %v", site.hits)
			}
			for seg, n := range site.hits {
				if n != tc.want {
					t.Errorf("%s asked to the site %d times, want %d", seg, n, tc.want)
				}
			}
		})
	}
}

// When the token expires mid-stream every player of the shared link asks for a
// new one: they must land on the same link again.
func TestFixLive_ExpiredLinkStaysCommon(t *testing.T) {
	for _, tc := range []struct {
		name, id, pre string
		same          bool
	}{
		{"common link", "t.livex1", "", true},
		{"the profile's own link", "t.livex2", `local _ = mycelium.context.get_secret("cookie")`, false},
		// Anonymous at first, the login only on the forced refresh: the new link
		// must not go to the other profile.
		{"login only on refresh", "t.livex3", `if args.force_refresh then local _ = mycelium.context.get_secret("cookie") end`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveShareEnv(t)
			// Loopback: the tests never fetch the link, and the prebuffer must not
			// reach a real host.
			loadLivePlugin(t, tc.id, "", tc.pre, "http://127.0.0.1:1")
			a, b := tc.id+"-anna", tc.id+"-luca"
			first := playAs(t, tc.id, "ch", a)
			playAs(t, tc.id, "ch", b)
			sid := b64url(tc.id + "\x00ch")
			var got [2]string
			var wg sync.WaitGroup
			for i, p := range []string{a, b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					u, _, err := reResolveShared(sid, pileus.Viewer{ProfileID: p})
					if err != nil {
						t.Errorf("%s: %v", p, err)
					}
					got[i] = u
				}()
			}
			wg.Wait()
			if got[0] == upstreamOf(t, first) {
				t.Fatal("the link was not renewed")
			}
			if (got[0] == got[1]) != tc.same {
				t.Fatalf("same link = %v, want %v:\n%s\n%s", got[0] == got[1], tc.same, got[0], got[1])
			}
			// The next device gets the renewed link, never one of a profile's own.
			next := upstreamOf(t, playAs(t, tc.id, "ch", tc.id+"-sara"))
			if (next == got[0]) != tc.same || (!tc.same && next == got[1]) {
				t.Fatalf("next Play on %s, renewed %v", next, got)
			}
		})
	}
}

const (
	tvCaps    = "hdr=1;hevc=1;h=2160;a=aac,ac3"
	phoneCaps = "hdr=0;hevc=0;h=1080;a=aac"
)

// A plugin that picks the link by what the device can play, or by where it is,
// must not have the TV's link handed to a phone. Devices alike still cost one
// download, and so do all of them when the plugin doesn't look.
func TestFixLive_SharedOnlyBetweenDevicesAlike(t *testing.T) {
	const (
		caps  = `local _ = mycelium.context.client_caps()`
		where = `local _ = mycelium.context.client_remote()`
		login = `local _ = mycelium.context.get_secret("cookie")`
	)
	tv, phone := pileus.Viewer{Caps: tvCaps}, pileus.Viewer{Caps: phoneCaps}
	for i, tc := range []struct {
		name, pre string
		a, b      pileus.Viewer
		same      bool
	}{
		{"plugin doesn't look", "", tv, phone, true},
		{"doesn't look, one outside home", "", tv, pileus.Viewer{Caps: tvCaps, Remote: true}, true},
		{"looks, TV and phone", caps, tv, phone, false},
		{"looks, two TVs alike", caps, tv, tv, true},
		{"looks, old app then TV", caps, pileus.Viewer{}, tv, false},
		{"looks, TV then old app", caps, tv, pileus.Viewer{}, false},
		{"looks, two old apps", caps, pileus.Viewer{}, pileus.Viewer{}, true},
		{"looks where, one outside home", where, tv, pileus.Viewer{Caps: tvCaps, Remote: true}, false},
		{"looks where, both at home", where, tv, tv, true},
		{"login and caps, alike", caps + "\n" + login, tv, tv, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveShareEnv(t)
			id := fmt.Sprintf("t.livedev%d", i)
			loadLivePlugin(t, id, "", tc.pre, newLiveSite(t).URL)
			a, b := tc.a, tc.b
			a.ProfileID, b.ProfileID = id+"-anna", id+"-luca"
			first := upstreamOf(t, playOn(t, id, "ch", a))
			second := upstreamOf(t, playOn(t, id, "ch", b))
			if (first == second) != tc.same {
				t.Fatalf("same link = %v, want %v:\n%s\n%s", first == second, tc.same, first, second)
			}
			// Renewed mid-stream, they stay together or apart just the same.
			sid := b64url(id + "\x00ch")
			ra, _, errA := reResolveShared(sid, a)
			rb, _, errB := reResolveShared(sid, b)
			if errA != nil || errB != nil {
				t.Fatal(errA, errB)
			}
			if ra == first || (ra == rb) != tc.same {
				t.Fatalf("renewed: same link = %v, want %v:\n%s\n%s", ra == rb, tc.same, ra, rb)
			}
			c := a
			c.ProfileID = id + "-sara"
			perProfile := strings.Contains(tc.pre, login)
			if next := upstreamOf(t, playOn(t, id, "ch", c)); (next == ra) == perProfile {
				t.Fatalf("next Play on a device like the first: %s, renewed %s", next, ra)
			}
		})
	}
}

// A link renewed mid-stream is asked for the same device as the first one: a
// phone outside home would otherwise get an address of the home network.
func TestFixRenewal_KeepsTheDevice(t *testing.T) {
	liveShareEnv(t)
	const id = "t.renewdev"
	loadLivePlugin(t, id, "", `local c = mycelium.context.client_caps()
		if not mycelium.context.client_remote() or not c or c.max_height ~= 1080 or c.audio ~= "aac" then
			error("wrong device")
		end`, "http://127.0.0.1:1")
	play := playOn(t, id, "film", pileus.Viewer{ProfileID: id + "-anna", Remote: true, Caps: phoneCaps})
	u, err := url.Parse(play)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reResolveShared(b64url(id+"\x00film"), sessionViewer(u.Query().Get("uid"))); err != nil {
		t.Fatalf("renewal: %v", err)
	}
}
