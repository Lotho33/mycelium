package logometa

import (
	"fmt"
	"testing"
	"time"
)

// bulkEntries fills a store with n measurements shaped like the ones plugins
// produce: a CDN logo URL and a complete Meta.
func bulkEntries(n int) map[string]*entry {
	m := make(map[string]*entry, n)
	at := now().Unix()
	for i := 0; i < n; i++ {
		m[fmt.Sprintf("https://cdn.plugin.example%d/images/logos/%d/logo.webp", i%97, i)] =
			&entry{Meta: Meta{W: 320, H: 90, Low: 0.1, Mid: 0.4, High: 0.9, DarkShare: 0.2,
				LightShare: 0.5, Coverage: 0.8, Color: 0x3366cc, Halo: "light"}, At: at, Version: metaVersion}
	}
	return m
}

// lookupAll reads every u once. All of them are measured and fresh, so the
// pass never reaches the queue, the network or the disk.
func lookupAll(urls []string) {
	for _, u := range urls {
		Lookup(u)
	}
}

// save() held mu.Lock() across json.Marshal(entries). A full store (maxEntries,
// ~3.3 MB of JSON) serialises in tens of ms and every Lookup — pileus calls it
// once per logo on every outbound response — waited for all of it: 400 Lookups
// on cached URLs went from ~0.2 ms to ~20 ms. Only the snapshot may be taken
// under the lock; the serialisation belongs outside it.
func TestFixSaveDoesNotSerializeUnderStoreLock(t *testing.T) {
	full := bulkEntries(maxEntries)
	urls := make([]string, 0, 400)
	for u := range full {
		urls = append(urls, u)
		if len(urls) == 400 {
			break
		}
	}
	t.Cleanup(func() {
		mu.Lock()
		entries = map[string]*entry{}
		dirty = false
		mu.Unlock()
	})

	start() // load() replaces entries: it has to run before the store is filled
	mu.Lock()
	entries = full
	mu.Unlock()

	// storePath() is already "" under testing.Testing(): no file IO in save().
	// What the same Lookups cost with no save in flight.
	ctrl := time.Duration(1 << 62)
	for i := 0; i < 3; i++ {
		t0 := time.Now()
		lookupAll(urls)
		if d := time.Since(t0); d < ctrl {
			ctrl = d
		}
	}

	// The Lookups run while save() is in flight (the sleep lets it reach the
	// serialisation): they must not wait for it. What the lock is held for has
	// to stay a small fraction of the whole save.
	mu.Lock()
	dirty = true
	mu.Unlock()
	done := make(chan struct{})
	var held time.Duration
	go func() {
		t0 := time.Now()
		save()
		held = time.Since(t0)
		close(done)
	}()
	time.Sleep(2 * time.Millisecond)
	t0 := time.Now()
	lookupAll(urls)
	blocked := time.Since(t0)
	<-done

	if gap := blocked - ctrl; gap >= held/2 {
		t.Fatalf("save() tiene il lock per ~%v dei %v che costa scrivere lo store: "+
			"%d Lookup su URL in cache costano %v invece di %v",
			gap, held, len(urls), blocked, ctrl)
	}
}
