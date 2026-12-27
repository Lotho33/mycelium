package pileus

import (
	"context"
	"sync"
	"testing"
	"time"

	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// totalCallers is how many callers are on any flight (tests): it does not
// depend on the shape of the flight keys, so a test can wait for a second
// caller without knowing which flight it joined.
func totalCallers() int {
	resolveFlights.mu.Lock()
	defer resolveFlights.mu.Unlock()
	n := 0
	for _, f := range resolveFlights.m {
		n += f.callers
	}
	return n
}

func profileCtx(profile string) context.Context {
	return context.WithValue(context.Background(), ctxKeyProfileID{}, profile)
}

// waitCallersProfile waits until n callers are on the flight of
// (p, streamID) for profile.
func waitCallersProfile(t *testing.T, streamID, profile string, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for resolveFlights.callers(resolveFlightKey("p", streamID, profile)) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s/%s: callers never reached %d", streamID, profile, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// The resolve runs with the caller's profile: the Lua SDK reads the plugin's
// secrets and writes per-profile state under it (engine/lua_sdk.go). So one
// profile's flight must never serve another profile's Play, or the second
// profile streams with the first one's links and its plugin is never called.
func TestResolveFlightDoesNotCrossProfiles(t *testing.T) {
	var (
		mu    sync.Mutex
		ran   []string
		gate  = make(chan struct{})
		start = make(chan string, 4)
	)
	run := func(ctx context.Context, _ engine.ProgressFunc) (*ResolvedStream, error) {
		pid := profileIDFromCtx(ctx)
		mu.Lock()
		ran = append(ran, pid)
		mu.Unlock()
		start <- pid
		// Every resolve stays in flight until the test releases them: a resolve
		// that returned at once could leave the map before the test looked.
		<-gate
		return &ResolvedStream{
			URL:     "https://cdn.example/" + pid + "/master.m3u8",
			Headers: map[string]string{"cookie": "session=account-" + pid},
		}, nil
	}

	aDone := make(chan *ResolvedStream, 1)
	go func() {
		rs, _, _, _ := resolveShared(profileCtx("profile-a"), "p", "s1", false, nil, run)
		aDone <- rs
	}()
	<-start // A's resolve is in flight, blocked on the gate

	bDone := make(chan *ResolvedStream, 1)
	go func() {
		rs, _, _, _ := resolveShared(profileCtx("profile-b"), "p", "s1", false, nil, run)
		bDone <- rs
	}()
	// Both callers are on a flight before anything is released: on A's one
	// (joined) or on one of B's own. Neither resolve can finish before the
	// gate opens, so B cannot start afresh once A's flight is gone.
	deadline := time.Now().Add(2 * time.Second)
	for totalCallers() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("profile B never reached the resolve flight group")
		}
		time.Sleep(time.Millisecond)
	}
	close(gate)

	rsA, rsB := <-aDone, <-bDone
	if rsA == nil || rsB == nil {
		t.Fatalf("results: A=%v B=%v", rsA, rsB)
	}
	if rsB.URL == rsA.URL {
		t.Fatalf("BUG: profile B received profile A's resolved stream (%s, cookie %s): the plugin was never called for B, so B streams with A's account links",
			rsB.URL, rsB.Headers["cookie"])
	}
	mu.Lock()
	got := append([]string(nil), ran...)
	mu.Unlock()
	bResolves := 0
	for _, pid := range got {
		if pid == "profile-b" {
			bResolves++
		}
	}
	if bResolves != 1 {
		t.Fatalf("resolves run = %v, want one for profile-b as well", got)
	}
	waitFlightsEmpty(t)
}

// A live link got with a profile's own login keeps that login's headers
// (cookies), and it outlives the Play by liveShareIdle: another profile must
// never be handed one.
func TestLiveShareDoesNotCrossProfiles(t *testing.T) {
	old := shareLiveEnabled
	shareLiveEnabled = func(string) bool { return true }
	t.Cleanup(func() { shareLiveEnabled = old })
	liveShares.Lock()
	liveShares.m = map[string]liveShare{}
	liveShares.Unlock()
	t.Cleanup(func() {
		liveShares.Lock()
		liveShares.m = map[string]liveShare{}
		liveShares.Unlock()
	})

	rsA := &ResolvedStream{
		URL:     "https://cdn.example/profile-a/live.m3u8",
		IsLive:  true,
		Headers: map[string]string{"cookie": "session=account-profile-a"},

		PerProfile: true,
	}
	liveShareStore("p", "ev1", Viewer{ProfileID: "profile-a"}, rsA)
	// Someone is watching the stream, so a profile-blind key would hand it out.
	managers.Sessions.Register("live-share-profile-test", &managers.StreamSession{
		PluginID: "p", SourceID: "ev1", IsLive: true, DeviceID: "live-share-profile-test",
	})
	t.Cleanup(func() { managers.Sessions.RevokeDevice("live-share-profile-test") })

	if got := liveShared("p", "ev1", Viewer{ProfileID: "profile-a"}); got != rsA {
		t.Fatalf("the resolving profile lost its own link: %v", got)
	}
	if got := liveShared("p", "ev1", Viewer{ProfileID: "profile-b"}); got != nil {
		t.Fatalf("BUG: profile B reused profile A's live link (%s, cookie %s)", got.URL, got.Headers["cookie"])
	}
	// The refresh follows the same key: the proxy re-resolves per profile.
	RefreshLiveShare("p", "ev1", Viewer{ProfileID: "profile-b"}, "https://cdn.example/profile-b/live.m3u8", nil, true, false)
	liveShares.Lock()
	kept := liveShares.m[resolveFlightKey("p", "ev1", "profile-a")].rs
	liveShares.Unlock()
	if kept != rsA {
		t.Fatalf("a refresh for another profile replaced profile A's link: %v", kept)
	}
}
