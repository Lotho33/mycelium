package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"
)

// Read coalescing for the entrypoints a user triggers directly (details,
// browse, search, filters, streams): a Lua call can't be cancelled, so a
// client retrying a slow call would start a second identical one. Identical
// calls share one flight, and a successful result is reused briefly.
//
// The flight outlives any single caller: a caller hanging up doesn't cancel
// what the others wait for, and it is cancelled once the last of them has
// gone — so a request nobody waits for stops the plugin too.

const (
	readCacheTTL = 30 * time.Second
	readCacheMax = 256
)

type readFlight struct {
	done   chan struct{}
	val    json.RawMessage
	err    error
	cancel context.CancelFunc

	// Guarded by the coalescer's mu. refs: how many callers are waiting;
	// idle: running while nobody is, it cancels the call when it fires.
	refs int
	idle *time.Timer
}

// abandonedReadGrace is how long a call nobody waits for any more keeps
// running: a client whose own deadline ran out asks again right away, and must
// find the call it was waiting for, not start it from scratch.
var abandonedReadGrace = 5 * time.Second

// wait returns the flight's outcome, or gives up when the caller's ctx ends.
// Giving up stops the call only when nobody else is waiting for it, nor asks
// for it again within abandonedReadGrace.
func (c *readCoalescer) wait(ctx context.Context, key string, f *readFlight) (json.RawMessage, error) {
	select {
	case <-f.done:
		return cloneRaw(f.val), f.err
	case <-ctx.Done():
		c.mu.Lock()
		f.refs--
		if f.refs == 0 && c.flights[key] == f {
			f.idle = time.AfterFunc(abandonedReadGrace, func() { c.abandon(key, f) })
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// abandon cancels a flight still without callers. It leaves the map first, so
// a call arriving now starts a new one instead of joining a cancelled one.
func (c *readCoalescer) abandon(key string, f *readFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f.refs > 0 || c.flights[key] != f {
		return
	}
	delete(c.flights, key)
	f.cancel()
}

type readEntry struct {
	val json.RawMessage
	exp time.Time
}

type readCoalescer struct {
	mu      sync.Mutex
	flights map[string]*readFlight
	cache   map[string]readEntry
}

// coalescibleRead reports whether ep is a read whose identical concurrent
// calls may be merged. resolve (per-attempt state, progress stream) and the
// catalogs (already cached by the gRPC handler) are deliberately left out.
func coalescibleRead(ep string) bool { return isReadEntrypoint(ep) }

func readKey(pluginID, ep, profileID string, args map[string]any) (string, bool) {
	// encoding/json sorts map keys, so equal args always give the same bytes.
	b, err := json.Marshal(args)
	if err != nil {
		return "", false
	}
	return pluginID + "\x00" + ep + "\x00" + profileID + "\x00" + string(b), true
}

func cloneRaw(b json.RawMessage) json.RawMessage {
	if b == nil {
		return nil
	}
	return append(json.RawMessage(nil), b...)
}

// do runs fn once per key at a time and shares its outcome. ctx is the
// caller's: when it ends the caller leaves, and the call behind the flight is
// cancelled only if it was the last one waiting.
func (c *readCoalescer) do(ctx context.Context, key string, fn func(context.Context) (json.RawMessage, error)) (json.RawMessage, error) {
	c.mu.Lock()
	if c.flights == nil {
		c.flights = map[string]*readFlight{}
		c.cache = map[string]readEntry{}
	}
	if e, ok := c.cache[key]; ok {
		if time.Now().Before(e.exp) {
			c.mu.Unlock()
			return cloneRaw(e.val), nil
		}
		delete(c.cache, key)
	}
	if f, ok := c.flights[key]; ok {
		f.refs++
		if f.idle != nil {
			f.idle.Stop()
			f.idle = nil
		}
		c.mu.Unlock()
		return c.wait(ctx, key, f)
	}
	flightCtx, cancel := context.WithCancel(context.Background())
	f := &readFlight{done: make(chan struct{}), cancel: cancel, refs: 1}
	c.flights[key] = f
	c.mu.Unlock()

	// Its own goroutine: the caller that started it may leave before fn does.
	go func() {
		// However fn ends — including a panic — the flight must be finished and
		// removed, or every later identical call would wait on it forever.
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[lua] read coalescer: PANIC recuperato: %v", r)
				f.val, f.err = nil, fmt.Errorf("panic: %v", r)
			}
			c.mu.Lock()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			if f.err == nil && len(f.val) > 0 && string(f.val) != "null" {
				c.storeLocked(key, f.val)
			}
			c.mu.Unlock()
			cancel()
			close(f.done)
		}()
		f.val, f.err = fn(flightCtx)
	}()

	return c.wait(ctx, key, f)
}

// storeLocked caches a successful, non-empty result. "null" means "not
// found" and may well exist a moment later, so it is never kept.
func (c *readCoalescer) storeLocked(key string, val json.RawMessage) {
	if len(c.cache) >= readCacheMax {
		now := time.Now()
		for k, e := range c.cache {
			if now.After(e.exp) {
				delete(c.cache, k)
			}
		}
		for k := range c.cache { // still full: make room, any entry will do
			if len(c.cache) < readCacheMax {
				break
			}
			delete(c.cache, k)
		}
	}
	c.cache[key] = readEntry{val: cloneRaw(val), exp: time.Now().Add(readCacheTTL)}
}
