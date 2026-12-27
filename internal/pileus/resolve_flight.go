package pileus

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"mycelium/internal/engine"
)

// Coalescing of stream resolves. One plugin resolve per (plugin, stream,
// profile) is in flight at a time: a Play that arrives while a warm
// (WarmStream) or another device's Play is resolving the same stream of the
// same profile joins it instead of starting a second extraction. Profiles are
// kept apart: the resolve runs with the profile that started it, and only its
// outcome tells whether the link depends on that profile. A live link that does
// not is then shared by every profile (live_share.go).
//
// The resolve runs detached from whoever started it, and each caller waits
// on its own ctx: a cancelled caller only stops waiting. A resolve started
// by a warm always finishes and fills the plugin's resolve cache (that is
// its point). One started by a Play is cancelled once every caller has gone
// (the user backed out): left running, an abandoned extraction would hold an
// interactive Lua state and the browser for up to the entrypoint timeout,
// and a user flipping through sources would find the plugin busy. Nothing is
// kept in Go once the flight ends: the plugin's cache is the one that knows
// when a token expires.

// resolveFlightTimeout caps a detached resolve. The Lua entrypoint has its
// own, shorter budget; this one only guards a backend that never returns.
var resolveFlightTimeout = 3 * time.Minute

// resolveRun performs the resolve for a flight; onProgress fans out to every
// caller.
type resolveRun func(ctx context.Context, onProgress engine.ProgressFunc) (*ResolvedStream, error)

type progressEvent struct{ status, message string }

type resolveFlight struct {
	done    chan struct{}
	ctx     context.Context // the resolve's own, detached from every caller
	cancel  context.CancelFunc
	warm    bool // started by a WarmStream
	callers int  // callers that started or joined it (under the group's mu)
	waiting int  // callers still waiting on it (under the group's mu)
	rs      *ResolvedStream
	err     error

	mu      sync.Mutex
	subs    map[uint64]engine.ProgressFunc
	nextSub uint64
	last    *progressEvent // replayed to late joiners
	// Serialises the subscriber callbacks, and is never held with f.mu or the
	// group's mu: a callback ends in a stream.Send that a client which stopped
	// reading blocks forever, and a joiner subscribes while holding the group's
	// mu. Held across one of those sends, it would stall every resolve of the
	// process instead of only this flight.
	fanout sync.Mutex
}

// subscribe adds fn to the progress fan-out and returns its unsub plus the
// event fn missed, to be replayed by replayMissed. Call with f.mu held.
func (f *resolveFlight) subscribeLocked(fn engine.ProgressFunc) (unsub func(), missed *progressEvent) {
	if fn == nil {
		return func() {}, nil
	}
	id := f.nextSub
	f.nextSub++
	f.subs[id] = fn
	return func() {
		f.mu.Lock()
		delete(f.subs, id)
		f.mu.Unlock()
	}, f.last
}

// replayMissed delivers a late joiner's missed event, with no lock held but
// f.fanout (so it stays in order with the fan-out). Skipped once a newer event
// exists: fn subscribed before that one was published, so it gets it anyway.
func (f *resolveFlight) replayMissed(fn engine.ProgressFunc, missed *progressEvent) {
	f.fanout.Lock()
	defer f.fanout.Unlock()
	f.mu.Lock()
	stale := f.last != missed
	f.mu.Unlock()
	if !stale {
		fn(missed.status, missed.message)
	}
}

// publish forwards a progress event to every subscriber, in order: the
// callbacks run under f.fanout, so a joiner never sees the replay and a newer
// event out of order. They run outside f.mu, which a joiner waits on while
// holding the group's mu.
func (f *resolveFlight) publish(status, message string) {
	f.mu.Lock()
	f.last = &progressEvent{status, message}
	fns := make([]engine.ProgressFunc, 0, len(f.subs))
	for _, fn := range f.subs {
		fns = append(fns, fn)
	}
	f.mu.Unlock()
	f.fanout.Lock()
	defer f.fanout.Unlock()
	for _, fn := range fns {
		fn(status, message)
	}
}

type resolveFlightGroup struct {
	mu sync.Mutex
	m  map[string]*resolveFlight
}

var resolveFlights = &resolveFlightGroup{m: map[string]*resolveFlight{}}

// The profile is in the key: the resolve runs with the caller's profile (its
// Lua SDK reads that profile's secrets and writes its per-profile state), so
// two profiles resolving the same stream get different links.
func resolveFlightKey(pluginID, streamID, profileID string) string {
	return pluginID + "\x00" + streamID + "\x00" + profileID
}

// inFlight reports whether a resolve for key is running.
func (g *resolveFlightGroup) inFlight(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.m[key]
	return ok
}

// callers is how many callers started or joined key's flight (tests).
func (g *resolveFlightGroup) callers(key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f, ok := g.m[key]; ok {
		return f.callers
	}
	return 0
}

// size is the number of flights running (tests).
func (g *resolveFlightGroup) size() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.m)
}

// do starts the resolve for key, or joins the one running, and waits for it
// or for ctx. joined reports that another caller had started it, leaderWarm
// that the one running was a warm. The started resolve keeps ctx's values
// (profile, device) but not its cancellation.
func (g *resolveFlightGroup) do(ctx context.Context, key string, warm bool, onProgress engine.ProgressFunc, run resolveRun) (rs *ResolvedStream, joined, leaderWarm bool, err error) {
	g.mu.Lock()
	f, joined := g.m[key]
	if !joined {
		f = &resolveFlight{done: make(chan struct{}), warm: warm, subs: map[uint64]engine.ProgressFunc{}}
		f.ctx, f.cancel = context.WithTimeout(context.WithoutCancel(ctx), resolveFlightTimeout)
		g.m[key] = f
	}
	f.callers++
	f.waiting++
	// Subscribed before the leader's goroutine starts, so it misses no event.
	f.mu.Lock()
	unsub, missed := f.subscribeLocked(onProgress)
	f.mu.Unlock()
	g.mu.Unlock()
	defer unsub()
	// The replay is a subscriber callback (a stream.Send): it goes out with
	// neither f.mu nor the group's mu held.
	if missed != nil {
		f.replayMissed(onProgress, missed)
	}

	if !joined {
		go g.run(key, f, run)
	}
	select {
	case <-f.done:
		g.leave(key, f, false)
		return f.rs, joined, f.warm, f.err
	case <-ctx.Done():
		g.leave(key, f, true)
		return nil, joined, f.warm, ctx.Err()
	}
}

// leave drops a caller from f. When the last one gave up waiting on a flight
// a Play started, the resolve is cancelled and the flight leaves the map at
// once, so the next caller starts afresh instead of joining a dying one.
func (g *resolveFlightGroup) leave(key string, f *resolveFlight, gaveUp bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f.waiting--
	if !gaveUp || f.waiting > 0 || f.warm {
		return
	}
	if g.m[key] == f {
		delete(g.m, key)
	}
	f.cancel()
}

func (g *resolveFlightGroup) run(key string, f *resolveFlight, run resolveRun) {
	defer f.cancel()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[pileus/resolve] PANIC nel resolve condiviso: %v", r)
			f.rs, f.err = nil, fmt.Errorf("resolve: panic: %v", r)
		}
		g.mu.Lock()
		if g.m[key] == f {
			delete(g.m, key)
		}
		g.mu.Unlock()
		close(f.done)
	}()
	f.rs, f.err = run(f.ctx, f.publish)
}

// resolveShared resolves streamID through the flight group. A Play
// (warm=false) that joined a warm runs once more after it: on success that
// is a hit on the cache the warm just filled, and it does what a Play does
// that a warm must not (per-profile writes such as the remembered
// language); on failure it is the Play's own attempt. joined reports that
// the caller found a resolve already running, joinedWarm that it was a
// warm's.
func resolveShared(ctx context.Context, pluginID, streamID string, warm bool, onProgress engine.ProgressFunc, run resolveRun) (rs *ResolvedStream, joined, joinedWarm bool, err error) {
	key := resolveFlightKeyCtx(ctx, pluginID, streamID)
	rs, joined, leaderWarm, err := resolveFlights.do(ctx, key, warm, onProgress, run)
	joinedWarm = joined && leaderWarm
	if !warm && joinedWarm && ctx.Err() == nil {
		rs, _, _, err = resolveFlights.do(ctx, key, false, onProgress, run)
	}
	return rs, joined, joinedWarm, err
}
