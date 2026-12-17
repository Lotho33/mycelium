package engine

import (
	"sync"
	"time"
)

// Backoff for scheduled tasks that keep failing. A task that times out holds
// a Lua state for its whole timeout and then costs a state rebuild; when the
// site behind it is down it does that on every tick, all day, for nothing.
// After taskBackoffAfter failures in a row a task's scheduled runs pause,
// twice as long at each further failure (taskBackoffBase … taskBackoffMax);
// the first success resets it. Per task: one broken task doesn't slow the
// plugin's other ones. In memory: a restart of the plugin or of the server
// starts over, and so does a manual run from the dashboard, which doesn't go
// through here.

const (
	taskBackoffAfter = 3
	taskBackoffBase  = time.Minute
	taskBackoffMax   = time.Hour
)

type taskBackoffEntry struct {
	fails int
	until time.Time
}

type taskBackoff struct {
	mu  sync.Mutex
	m   map[string]*taskBackoffEntry
	now func() time.Time
}

func (b *taskBackoff) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// paused reports how long fn's scheduled runs still wait (0 = run now).
func (b *taskBackoff) paused(fn string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.m[fn]
	if e == nil {
		return 0
	}
	if d := e.until.Sub(b.clock()); d > 0 {
		return d
	}
	return 0
}

// record notes a run's outcome and returns the pause it starts (0 = none).
func (b *taskBackoff) record(fn string, ok bool) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		delete(b.m, fn)
		return 0
	}
	if b.m == nil {
		b.m = map[string]*taskBackoffEntry{}
	}
	e := b.m[fn]
	if e == nil {
		e = &taskBackoffEntry{}
		b.m[fn] = e
	}
	e.fails++
	if e.fails < taskBackoffAfter {
		return 0
	}
	d := taskBackoffBase
	for i := taskBackoffAfter; i < e.fails && d < taskBackoffMax; i++ {
		d *= 2
	}
	if d > taskBackoffMax {
		d = taskBackoffMax
	}
	e.until = b.clock().Add(d)
	return d
}
