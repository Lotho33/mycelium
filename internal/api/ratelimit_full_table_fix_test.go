package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// idleTTL is the sweeper's idle threshold (ratelimit.go), spelled out here so
// this file compiles and fails against the unfixed limiter too.
const idleTTL = 10 * time.Minute

// distinctIP builds the i-th address of a /16 so every call gets its own bucket.
func distinctIP(prefix string, i int) string {
	return fmt.Sprintf("%s.%d.%d", prefix, i>>8, i&0xff)
}

// fillTable gives every one of n distinct addresses a fresh bucket.
func fillTable(t *testing.T, rl *rateLimiter, n int, prefix string) {
	t.Helper()
	for i := 0; i < n; i++ {
		if !rl.allow(distinctIP(prefix, i)) {
			t.Fatalf("a fresh bucket for %s was refused at %d entries", distinctIP(prefix, i), len(rl.buckets))
		}
	}
}

// idleCount reports how many buckets the sweeper's predicate would reclaim.
func idleCount(rl *rateLimiter, now time.Time) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	n := 0
	for _, b := range rl.buckets {
		if b.lastRefil.Before(now.Add(-idleTTL)) {
			n++
		}
	}
	return n
}

func tableSize(rl *rateLimiter) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.buckets)
}

// A full bucket table must not become a global kill switch: an address with no
// bucket yet has to get one even when 20000 fresh (non-reclaimable) keys already
// fill it.
func TestRateLimiterFullTableDoesNotRefuseEveryone(t *testing.T) {
	rl := &rateLimiter{buckets: map[string]*tokenBucket{}, rate: 0, capacity: 1}
	fillTable(t, rl, maxRateBuckets, "198.18")

	// Every bucket was just touched: nothing is reclaimable by the sweep.
	if got := idleCount(rl, time.Now()); got != 0 {
		t.Fatalf("%d buckets look idle, want none: the flood keys are all fresh", got)
	}

	if !rl.allow("203.0.113.55") {
		t.Fatalf("a never-seen address was refused with a full table (%d entries): the cap blocks every other client", tableSize(rl))
	}
	if got := tableSize(rl); got > maxRateBuckets {
		t.Fatalf("table holds %d entries, over the %d cap", got, maxRateBuckets)
	}
}

// With reclaimable buckets in the table, the new key must be served out of the
// space the sweep frees, not by dropping a fresh bucket.
func TestRateLimiterFullTableSweepsIdleBucketsFirst(t *testing.T) {
	rl := &rateLimiter{buckets: map[string]*tokenBucket{}, rate: 0, capacity: 1}
	fillTable(t, rl, maxRateBuckets, "198.19")

	cutoff := time.Now().Add(-idleTTL - time.Minute)
	rl.mu.Lock()
	aged, n := 0, 0
	for _, b := range rl.buckets {
		if n%2 == 0 {
			b.lastRefil = cutoff
			aged++
		}
		n++
	}
	rl.mu.Unlock()
	if aged != maxRateBuckets/2 {
		t.Fatalf("aged %d buckets, want %d", aged, maxRateBuckets/2)
	}

	if !rl.allow("203.0.113.99") {
		t.Fatalf("a never-seen address was refused with %d reclaimable buckets", aged)
	}
	if got := idleCount(rl, time.Now()); got != 0 {
		t.Fatalf("%d idle buckets survived the insert, want 0", got)
	}
	if got := tableSize(rl); got != aged+1 {
		t.Fatalf("table holds %d entries, want the %d idle ones dropped plus the new key", got, aged)
	}
}

// Same outage through the HTTP layer: behind a trusted proxy the bucket key is
// whatever the client put in X-Forwarded-For, so one host fills the table, and
// the next address must still be served.
func TestRateLimitMiddlewareFullTableStillServesANewAddress(t *testing.T) {
	withTrustedProxyNetworks(t, "")

	rl := &rateLimiter{buckets: map[string]*tokenBucket{}, rate: 0, capacity: 1}
	served := 0
	h := rateLimitMiddleware(rl, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		w.WriteHeader(http.StatusOK)
	}))

	for i := 0; i < maxRateBuckets; i++ {
		w := httptest.NewRecorder()
		h(w, newReqWithXFF("127.0.0.1:40000", distinctIP("203.0", i)))
		if w.Code != http.StatusOK {
			t.Fatalf("flood request %d got %d, want 200", i, w.Code)
		}
	}

	w := httptest.NewRecorder()
	h(w, newReqWithXFF("127.0.0.1:40001", "192.0.2.10"))
	if w.Code == http.StatusTooManyRequests {
		t.Fatalf("a never-seen address got 429 with a full table: every client is rate limited out")
	}
	if served != maxRateBuckets+1 {
		t.Fatalf("handler ran %d times, want %d", served, maxRateBuckets+1)
	}
}
