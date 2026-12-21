package logometa

import (
	"bytes"
	"context"
	"image"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A measurement already in flight when Forget() runs (factory reset / wipe)
// must not come back: Forget drops the file, and the saver would rewrite it
// with data older than the wipe.
func TestForgetNotUndoneByInFlightMeasure(t *testing.T) {
	start()

	path := filepath.Join(t.TempDir(), "logo_meta.json")
	origStorePath := storePath
	storePath = func() string { return path }
	defer func() { storePath = origStorePath }()

	const u = "https://example.com/slow.png"
	// The file as it was before the wipe.
	if err := os.WriteFile(path, []byte(`{"`+u+`":{"w":400,"h":100,"ds":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	origFetch := fetch
	fetch = func(_ context.Context, _ string) (image.Image, error) {
		once.Do(func() { close(started) })
		<-release
		return logo(black, black, 1), nil
	}
	defer func() { fetch = origFetch }()

	mu.Lock()
	entries = map[string]*entry{}
	pending = map[string]bool{}
	dirty = false
	mu.Unlock()

	enqueue(u)
	<-started // the fetch is in flight now

	Forget() // wipe: entries dropped, file removed

	close(release) // the in-flight measure comes back after the wipe

	// Wait for that measure to write (or for a quiet period proving it did not).
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.RLock()
		n := len(entries)
		mu.RUnlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.RLock()
	_, back := entries[u]
	mu.RUnlock()
	if back {
		t.Errorf("dopo Forget(): l'entry in volo e' riscritta (%d entries)", len(entries))
	}

	save() // what the saver tick does every saveEvery
	data, err := os.ReadFile(path)
	if err == nil && bytes.Contains(data, []byte(u)) {
		t.Errorf("dopo il wipe il file e' riscritto (%d byte): %s", len(data), data)
	}
}
