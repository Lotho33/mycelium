package pileus

import (
	"sync"
	"testing"
	"time"

	"mycelium/internal/managers"
)

// Regression: the last_seen_at UPDATE must not run on the RPC path.
// deviceActive is called by authenticate() for every RPC, and SQLite admits a
// single writer even in WAL: with a writer busy (UpsertProgress, a VACUUM INTO
// backup, an import, a download) a synchronous UPDATE here makes read-only
// RPCs — ListPlugins, GetContinueWatching, GetCatalog — wait behind
// busy_timeout(5000) before their handler is ever reached.
//
// The fake deviceSeen stands in for that busy writer: it is entered, then
// holds until the test releases it.
func TestDeviceActiveDoesNotWriteLastSeenOnTheRPCPath(t *testing.T) {
	setupAuthTestDB(t)

	const id = "dev-seen-sync"
	origLookup := deviceActiveLookup
	deviceActiveLookup = func(string) (bool, string, error) { return true, "", nil }
	deviceActiveCache.Delete(id)

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	origSeen := deviceSeen
	deviceSeen = func(*managers.DBManager, string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		unblock()
		deviceSeen = origSeen
		deviceActiveLookup = origLookup
		deviceActiveCache.Delete(id)
	})

	done := make(chan bool, 1)
	go func() {
		ok, _ := deviceActive(id, "")
		done <- ok
	}()

	select {
	case active := <-done:
		if !active {
			t.Fatalf("deviceActive(%q) = false, want true", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deviceActive blocked in the last_seen_at UPDATE: the write is on the RPC path")
	}

	// The write must still be scheduled and still held: it runs off the RPC
	// path, so it cannot have completed before deviceActive returned.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("last_seen_at was never written")
	}
}

// Regression: when the deviceActiveCacheTTL entry expires while the client
// fires several RPCs at once (a TV waking up on the home screen), all of them
// miss the cache together. Each miss must not add its own UPDATE
// pileus_devices: they would all collide on SQLite's single writer.
func TestDeviceActiveBurstWritesLastSeenOnce(t *testing.T) {
	setupAuthTestDB(t)

	const id = "dev-seen-burst"
	const rpcs = 8
	origLookup := deviceActiveLookup
	// Every lookup drops the cached entry, the way a concurrent re-pairing or
	// revocation does (upsertDevice/RevokeDevice call forgetDeviceActive): the
	// whole burst misses the cache instead of the first RPC repopulating it.
	deviceActiveLookup = func(string) (bool, string, error) {
		forgetDeviceActive(id)
		return true, "", nil
	}
	deviceActiveCache.Delete(id)

	var mu sync.Mutex
	writes := 0
	release := make(chan struct{})
	entered := make(chan struct{}, rpcs)
	origSeen := deviceSeen
	deviceSeen = func(*managers.DBManager, string) {
		mu.Lock()
		writes++
		mu.Unlock()
		entered <- struct{}{}
		<-release
	}
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		unblock()
		deviceSeen = origSeen
		deviceActiveLookup = origLookup
		deviceActiveCache.Delete(id)
	})

	// The RPCs are released together, as the client's home screen does.
	var wg sync.WaitGroup
	arrived, start := make(chan struct{}, rpcs), make(chan struct{})
	for i := 0; i < rpcs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			arrived <- struct{}{}
			<-start
			if ok, _ := deviceActive(id, ""); !ok {
				t.Errorf("deviceActive(%q) = false, want true", id)
			}
		}()
	}
	for i := 0; i < rpcs; i++ {
		<-arrived
	}
	close(start)

	// Bounded: without coalescing every RPC blocks in the synchronous UPDATE
	// and none of them would ever return.
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
	}
	unblock()
	<-finished

	// The one scheduled write has started by now; a duplicate would already
	// have counted itself.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
	}
	mu.Lock()
	got := writes
	mu.Unlock()
	if got != 1 {
		t.Fatalf("last_seen_at written %d times for %d concurrent RPCs, want 1", got, rpcs)
	}
}
