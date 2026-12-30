package api

import (
	"sync"
	"testing"

	"mycelium/internal/pileus"
)

// When a token expires every player of a live re-resolves at the same instant.
// The sweep that keeps reResolveCache small must not throw away the entry a
// concurrent caller is still resolving: an entry that was never resolved (its
// at is the zero time) is not an old one, and dropping it makes the players
// part ways on two links — two downloads of the same live instead of one.
func TestFixLive_RenewalRaceStaysOneLink(t *testing.T) {
	const id = "t.racerace"
	// A loopback base: nothing here fetches the link, and the prebuffer must
	// not reach a real host.
	liveShareEnv(t)
	loadLivePlugin(t, id, "", "", "http://127.0.0.1:1")
	playAs(t, id, "ch", id+"-anna")
	playAs(t, id, "ch", id+"-luca")
	sid := b64url(id + "\x00ch")

	profiles := []string{id + "-anna", id + "-luca", id + "-sara"}
	// The cooldown outlives the loop, so every round starts from an empty cache
	// and races on the same fresh entry.
	for round := 0; round < 100; round++ {
		got := make([]string, len(profiles))
		var wg sync.WaitGroup
		for i, p := range profiles {
			wg.Add(1)
			go func() {
				defer wg.Done()
				u, _, err := reResolveShared(sid, pileus.Viewer{ProfileID: p})
				if err != nil {
					t.Errorf("%s: %v", p, err)
					return
				}
				got[i] = u
			}()
		}
		wg.Wait()
		if got[0] == "" {
			continue
		}
		for i := 1; i < len(got); i++ {
			if got[i] != got[0] {
				t.Fatalf("round %d: %d links for one live:\n%s\n%s\n%s", round+1, i+1, got[0], got[1], got[2])
			}
		}
		reResolveMu.Lock()
		reResolveCache = map[string]*reResolveEntry{}
		reResolveMu.Unlock()
	}
}
