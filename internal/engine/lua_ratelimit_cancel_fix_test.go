package engine

import (
	"context"
	"sync"
	"testing"
	"time"
)

func bucketTokens(b *tokenBucket) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tokens
}

// A cancelled wait must give back the token reserve() took: otherwise every
// externally cancelled call (entrypoint deadline, client disconnect, pool
// shutdown) leaves the shared bucket deeper and the plugin locks itself out.
func TestRatelimit_CancelledWaitReturnsItsToken(t *testing.T) {
	const plugin = "rlcancel"
	t.Cleanup(func() { pluginLimiters.dropPlugin(plugin) })
	pluginLimiters.set(plugin, "svc", 1, 1)
	b := pluginLimiters.bucket(plugin, "svc")

	ctx, cancel := context.WithCancel(context.Background())
	// 1 burst token, so the first wait sleeps 0 and the second one sleeps ~1s.
	if !pluginLimiters.wait(ctx, plugin, "svc", 5*time.Second) {
		t.Fatal("first wait gave up")
	}
	cancel()
	if pluginLimiters.wait(ctx, plugin, "svc", 5*time.Second) {
		t.Fatal("cancelled wait returned true")
	}
	if got := bucketTokens(b); got < -0.5 {
		t.Fatalf("tokens = %v after one cancelled wait, want ~0", got)
	}
	if _, ok := b.reserve(time.Now(), maxRatelimitWait); !ok {
		t.Fatalf("next caller denied after one cancelled wait (tokens = %v)", bucketTokens(b))
	}
}

// Audit scenario: a burst of cancelled waits (network.get_many worker pool
// shutting down) must not push the bucket past maxRatelimitWait.
func TestRatelimit_CancelledBurstDoesNotLockOutThePlugin(t *testing.T) {
	const plugin = "rlcancelburst"
	const n = 150
	t.Cleanup(func() { pluginLimiters.dropPlugin(plugin) })
	pluginLimiters.set(plugin, "svc", 1, 1)
	b := pluginLimiters.bucket(plugin, "svc")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pluginLimiters.wait(ctx, plugin, "svc", maxRatelimitWait)
		}()
	}
	time.Sleep(150 * time.Millisecond) // every reserve() has passed by now
	cancel()
	wg.Wait()

	if got := bucketTokens(b); got < -0.5 {
		t.Fatalf("%d cancelled waits left tokens = %v, want ~0", n, got)
	}
	if d, ok := b.reserve(time.Now(), maxRatelimitWait); !ok {
		t.Fatalf("no request was sent but the next caller is denied: wait %v, tokens = %v", d, bucketTokens(b))
	}
}
