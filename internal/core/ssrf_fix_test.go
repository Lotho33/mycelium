package core

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A cold cache must cost one resolver query per host, not one per connection:
// prebuffer and segment clients open up to MaxIdleConnsPerHost connections to
// the same CDN host at once, and the cache is filled only once the first
// lookup returns.
func TestGuardLookupCoalescesConcurrentLookups(t *testing.T) {
	const callers = 32
	host := "cold-cdn.example"
	entered := make(chan struct{})
	release := make(chan struct{})
	arrived := make(chan struct{}, callers-1)
	queries := atomic.Int32{}

	fakeDNS(t,
		func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			if queries.Add(1) == 1 {
				// Hold the first query until every other caller has reached
				// guardLookup: the flight it registers is what they must join.
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
			} else {
				// A query that starts anyway must outlast the others' arrival,
				// so it cannot warm the cache and hide the pile-up.
				select {
				case <-time.After(20 * time.Millisecond):
				case <-ctx.Done():
				}
			}
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("unused") },
	)

	ips := make([][]net.IPAddr, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	leader := func(i int) {
		defer wg.Done()
		ips[i], errs[i] = guardLookup(context.Background(), host)
	}
	wg.Add(1)
	go leader(0)
	<-entered

	for i := 1; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			arrived <- struct{}{}
			ips[i], errs[i] = guardLookup(context.Background(), host)
		}(i)
	}
	for i := 1; i < callers; i++ {
		<-arrived
	}
	// Let the callers reach the in-flight map before the leader caches.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := queries.Load(); n != 1 {
		t.Fatalf("resolver queries = %d, want 1: concurrent lookups of one host must share a single query", n)
	}
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d: guardLookup errored: %v", i, errs[i])
		}
		if len(ips[i]) != 1 || ips[i][0].IP.String() != "93.184.216.34" {
			t.Fatalf("caller %d: guardLookup = %v, want the shared answer", i, ips[i])
		}
	}
}

// A caller that joins an in-flight lookup must not inherit its failure: the
// caller that started it may go away, or allow itself less time (CheckURLNotSSRF
// gives the lookup 3s), and every other connection to the same host still
// needs its own answer.
func TestGuardLookupWaiterReresolvesAfterFailedSharedLookup(t *testing.T) {
	host := "flaky-cdn.example"
	entered := make(chan struct{})
	release := make(chan struct{})
	queries := atomic.Int32{}

	fakeDNS(t,
		func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			if queries.Add(1) == 1 {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, errors.New("resolver timed out")
			}
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("unused") },
	)

	leaderErr := make(chan error, 1)
	go func() {
		_, err := guardLookup(context.Background(), host)
		leaderErr <- err
	}()
	<-entered

	waiterIPs := make(chan []net.IPAddr, 1)
	waiterErr := make(chan error, 1)
	go func() {
		ips, err := guardLookup(context.Background(), host)
		waiterIPs <- ips
		waiterErr <- err
	}()
	// The leader is parked in the resolver, so the waiter joins its flight.
	time.Sleep(100 * time.Millisecond)
	close(release)

	if err := <-leaderErr; err == nil {
		t.Fatal("leader: want an error, the resolver failed")
	}
	if err := <-waiterErr; err != nil {
		t.Fatalf("waiter: guardLookup failed with the leader's error: %v", err)
	}
	if ips := <-waiterIPs; len(ips) != 1 || ips[0].IP.String() != "93.184.216.34" {
		t.Fatalf("waiter: want the resolver's answer, got %v", ips)
	}
	if n := queries.Load(); n != 2 {
		t.Fatalf("resolver queries = %d, want 2 (the leader's failed attempt plus the waiter's own)", n)
	}
}
