package logometa

import (
	"bytes"
	"context"
	"image"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// A URL that is only waiting in the queue when Forget() runs (factory reset /
// wipe plugin data) must not be fetched after the wipe: the generation has to
// be the one of the moment the URL was queued, not the one a free worker reads
// when it finally picks the URL up.
func TestFixForgetInvalidatesQueuedURLs(t *testing.T) {
	start()

	path := filepath.Join(t.TempDir(), "logo_meta.json")
	origStorePath := storePath
	storePath = func() string { return path }
	defer func() { storePath = origStorePath }()

	mu.Lock()
	entries = map[string]*entry{}
	pending = map[string]bool{}
	dirty = false
	mu.Unlock()

	const (
		blockerA = "https://example.com/busy-a.png"
		blockerB = "https://example.com/busy-b.png"
		target   = "https://example.com/queued-before-wipe.png"
		sentinel = "https://example.com/after-wipe.png"
	)

	var (
		fmu     sync.Mutex
		fetched []string
	)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	origFetch := fetch
	fetch = func(_ context.Context, u string) (image.Image, error) {
		fmu.Lock()
		fetched = append(fetched, u)
		fmu.Unlock()
		if u == blockerA || u == blockerB {
			<-release // both workers stay busy until the test lets them go
		}
		return logo(black, black, 1), nil
	}
	defer func() { fetch = origFetch }()

	Lookup(blockerA)
	Lookup(blockerB)
	waitFor(t, func() bool { // the two workers are inside fetch() now
		fmu.Lock()
		defer fmu.Unlock()
		return len(fetched) == 2
	})

	Lookup(target) // nothing to measure it with: it only waits in the queue
	waitFor(t, func() bool {
		mu.RLock()
		defer mu.RUnlock()
		return pending[target]
	})

	Forget() // factory reset / wipe plugin data

	if n := len(queue); n != 0 {
		t.Errorf("Forget() left %d pre-wipe URLs in the queue, want 0", n)
	}

	unblock()
	// The queue is FIFO: once the sentinel is measured, every URL queued
	// before it has been taken out of it (and, unfixed, measured).
	Lookup(sentinel)
	waitFor(t, func() bool { _, ok := Lookup(sentinel); return ok })

	fmu.Lock()
	got := append([]string(nil), fetched...)
	fmu.Unlock()
	for _, u := range got {
		if u == target {
			t.Errorf("%s fetched after Forget(): fetched=%v", target, got)
		}
	}

	mu.RLock()
	_, kept := entries[target]
	mu.RUnlock()
	if kept {
		t.Errorf("%s kept in entries after Forget() (%d entries)", target, len(entries))
	}

	save() // what the saver tick does every saveEvery
	data, err := os.ReadFile(path)
	if err == nil && bytes.Contains(data, []byte(target)) {
		t.Errorf("wipe undone on disk (%d byte): %s", len(data), data)
	}
}
