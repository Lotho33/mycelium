package engine

import (
	"sync"
	"time"
)

// Catalog lists for ListPlugins without waiting on Lua. A plugin with a
// catalog_list entrypoint needs a free Lua state to answer, and its pool can
// be busy for minutes (a slow resolve, a watchdog): ListPlugins used to wait
// for it, the client's deadline (20 s) ran out and Pileus showed "server
// unreachable" while the server was fine. Now the last list is kept per
// plugin version and refreshed in the background, one call at a time; a
// caller waits at most catDefsWait for a refresh and otherwise gets the last
// known list (the manifest's when there is none yet). A stale list of the
// same version is served at once — stale-while-revalidate — so a caller never
// blocks on Lua for a list it already has; only a version with nothing known
// yet waits.

const (
	// catDefsFresh: a list younger than this is served without a refresh.
	catDefsFresh = 20 * time.Second
	// catDefsWait: how long a caller waits for a refresh under way.
	catDefsWait = 2 * time.Second
)

type catDefsEntry struct {
	defs    []LuaCatalogDef
	version string
	at      time.Time
}

type catalogDefsCache struct {
	mu      sync.Mutex
	entries map[string]catDefsEntry
	flights map[string]chan struct{}
	now     func() time.Time
	wait    time.Duration
}

func newCatalogDefsCache() *catalogDefsCache {
	return &catalogDefsCache{
		entries: map[string]catDefsEntry{},
		flights: map[string]chan struct{}{},
		now:     time.Now,
		wait:    catDefsWait,
	}
}

// get returns the catalog list of plugin id at version. load runs the
// plugin's catalog_list (ok=false: failed, nothing to keep); fallback is the
// manifest's list.
func (c *catalogDefsCache) get(id, version string, load func() ([]LuaCatalogDef, bool), fallback []LuaCatalogDef) []LuaCatalogDef {
	c.mu.Lock()
	e, have := c.entries[id]
	have = have && e.version == version
	if have && c.now().Sub(e.at) < catDefsFresh {
		c.mu.Unlock()
		return e.defs
	}
	ch, running := c.flights[id]
	if !running {
		ch = make(chan struct{})
		c.flights[id] = ch
		go func() {
			defs, ok := load()
			c.mu.Lock()
			if ok {
				c.entries[id] = catDefsEntry{defs: defs, version: version, at: c.now()}
			}
			delete(c.flights, id)
			c.mu.Unlock()
			close(ch)
		}()
	}
	c.mu.Unlock()

	// Known list of this version, just stale: keep it, the refresh above is
	// already running and will replace it. Waiting here would serialise every
	// caller of ListPlugins on the Lua pool.
	if have {
		return e.defs
	}

	select {
	case <-ch:
		c.mu.Lock()
		e2, ok := c.entries[id]
		c.mu.Unlock()
		if ok && e2.version == version {
			return e2.defs
		}
	case <-time.After(c.wait):
	}
	return fallback
}

var catalogDefs = newCatalogDefsCache()
