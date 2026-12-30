package logometa

import (
	"bytes"
	"context"
	"image"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// A URL a worker had already taken out of the queue when Forget() runs
// (factory reset / wipe plugin data) is no longer in the queue, so drainQueue()
// cannot drop it: the generation check in measure() is the only guard left, and
// it has to compare with the generation the URL was queued under. Reading the
// current generation into the very variable the write-back defer compares with
// turns that drop into a write: the pre-wipe URL comes back in entries as a
// successful measurement of nothing (Meta{} with no Fail, i.e. okTTL), is saved
// on disk and answers Lookup as measured for 30 days, never measured again.
func TestFixMeasureAfterForgetDoesNotRewriteWipedEntries(t *testing.T) {
	start()

	path := filepath.Join(t.TempDir(), "logo_meta.json")
	setHook(t, &storePath, func() string { return path })

	const (
		preWipe  = "https://cdn.example.com/pre-wipe-logo.png"
		postWipe = "https://cdn.example.com/after-wipe-logo.png"
	)

	var fetched atomic.Int32
	setHook(t, &fetch, func(_ context.Context, _ string) (image.Image, error) {
		fetched.Add(1)
		return logo(black, black, 1), nil
	})

	mu.Lock()
	entries = map[string]*entry{}
	pending = map[string]bool{}
	dirty = false
	queued := generation // the worker took the URL out of the queue under this one
	mu.Unlock()

	Forget() // factory reset / wipe plugin data: the worker still holds the URL

	measure(preWipe, queued) // the worker reaches it only after the wipe

	if n := fetched.Load(); n != 0 {
		t.Errorf("%s fetched after Forget(): %d fetch", preWipe, n)
	}
	mu.RLock()
	e := entries[preWipe]
	kept := len(entries)
	mu.RUnlock()
	if e != nil {
		t.Errorf("%s rewritten in entries after the wipe (Meta %+v, fail %q, %d entries): "+
			"Lookup would answer measured and ok for okTTL", preWipe, e.Meta, e.Fail, kept)
	}

	save() // what the saver tick does every saveEvery
	if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte(preWipe)) {
		t.Errorf("wipe undone on disk (%d byte): %s", len(data), data)
	}

	// A URL queued after the wipe is measured and kept as usual: the guard
	// drops what the wipe invalidated, not every measurement.
	mu.RLock()
	cur := generation
	mu.RUnlock()
	measure(postWipe, cur)
	m, ok := Lookup(postWipe)
	if !ok || m.W != 400 {
		t.Errorf("%s not kept after the wipe (ok=%v, meta %+v)", postWipe, ok, m)
	}
}
