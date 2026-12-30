package managers

import (
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSegCacheGetDoesNotHoldLockWhileCopying is the regression test for the
// warm-cache read path: Get must not hold the cache mutex across the copy of
// the body. Every /proxy segment and playlist read goes through it, so a copy
// under the mutex serialises all readers behind one memcpy at a time and stalls
// Put / Has / the LRU eviction along with them.
//
// The probe is the mutex itself: two readers hammer Get on a body big enough
// that one read holds the cache for a measurable while, and the test times Has —
// a map lookup and a comparison, no copy. A wait of that order can only mean
// Get was still holding the mutex to copy.
func TestSegCacheGetDoesNotHoldLockWhileCopying(t *testing.T) {
	const bodySize = 4 << 20 // 4 MiB, one read of which holds the cache long enough to measure.

	c := newTestSegCache(bodySize*4, time.Minute)
	c.Put("seg", make([]byte, bodySize))

	// What one read costs on this machine, so the threshold below scales with
	// the hardware instead of being a magic number.
	c.Get("seg") // warm the pages
	costs := make([]time.Duration, 0, 5)
	for range 5 {
		s := time.Now()
		c.Get("seg")
		costs = append(costs, time.Since(s))
	}
	sort.Slice(costs, func(i, j int) bool { return costs[i] < costs[j] })
	getCost := costs[len(costs)/2]
	if getCost < 200*time.Microsecond {
		t.Skipf("a Get of %d bytes takes %v here, too short to probe the mutex", bodySize, getCost)
	}
	threshold := getCost / 4

	var wg sync.WaitGroup
	var served atomic.Int64
	stop := make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				b, ok := c.Get("seg")
				if !ok || len(b) != bodySize {
					return
				}
				served.Add(1)
			}
		}()
	}
	// Let the readers reach steady state before sampling.
	warm := time.Now().Add(2 * getCost)
	for served.Load() < 4 && time.Now().Before(warm) {
		time.Sleep(time.Millisecond)
	}

	waits := make([]time.Duration, 0, 1<<16)
	window := 20 * getCost
	if window > 300*time.Millisecond {
		window = 300 * time.Millisecond
	}
	end := time.Now().Add(window)
	for len(waits) < cap(waits) && time.Now().Before(end) {
		s := time.Now()
		c.Has("seg")
		waits = append(waits, time.Since(s))
	}
	close(stop)
	wg.Wait()

	if served.Load() < 4 {
		t.Fatalf("readers served only %d Gets, the probe never ran", served.Load())
	}
	sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
	median := waits[len(waits)/2]
	t.Logf("Get of %d bytes costs %v; %d Has samples: median %v, p90 %v, max %v, threshold %v",
		bodySize, getCost, len(waits), median, waits[len(waits)*9/10], waits[len(waits)-1], threshold)

	if median > threshold {
		t.Errorf("Get holds the cache mutex while copying: median Has wait %v is above %v, a quarter of one %v Get; the copy must run after the Unlock",
			median, threshold, getCost)
	}
}
