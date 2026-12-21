package logometa

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// withStorePath points save()/load() at a caller-controlled file and restores
// the package state afterwards.
func withStorePath(t *testing.T, path func() string) {
	t.Helper()
	old := storePath
	storePath = path
	t.Cleanup(func() {
		mu.Lock()
		entries = map[string]*entry{}
		dirty = false
		mu.Unlock()
		storePath = old
	})
}

// A failed save() must keep dirty set, or the next save() exits on !dirty and
// the store is never written again.
func TestFixSaveRetriesAfterMkdirAllFailure(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "data", "logo_meta.json") // MkdirAll fails: ENOTDIR
	withStorePath(t, func() string { return path })

	mu.Lock()
	entries = map[string]*entry{"https://x.example/a.svg": {Meta: Meta{W: 10, H: 20}, At: now().Unix()}}
	dirty = true
	mu.Unlock()

	save()
	if data, err := os.ReadFile(path); err == nil {
		t.Fatalf("scritto dove non si può: %s", data)
	}
	if !dirty {
		t.Fatal("dirty=false dopo un save() fallito su MkdirAll")
	}

	// The very same path is writable now: the next save() has to persist.
	path = filepath.Join(root, "data", "logo_meta.json")
	save()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("persistenza morta per sempre: %v", err)
	}
	var got map[string]entry
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["https://x.example/a.svg"].W != 10 {
		t.Fatalf("entry non persistita: %s", data)
	}
	mu.RLock()
	saved := !dirty
	mu.RUnlock()
	if !saved {
		t.Fatal("dirty ancora true dopo un save() riuscito")
	}
}

func TestFixSaveRetriesAfterMarshalFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "logo_meta.json")
	withStorePath(t, func() string { return path })

	mu.Lock()
	entries = map[string]*entry{"https://x.example/a.svg": {Meta: Meta{Low: float32(math.NaN())}, At: now().Unix()}}
	dirty = true
	mu.Unlock()

	save() // json.Marshal fails on NaN
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scritto dopo un Marshal fallito: %v", err)
	}
	if !dirty {
		t.Fatal("dirty=false dopo un save() fallito su Marshal")
	}

	mu.Lock()
	entries["https://x.example/a.svg"].Low = 0.5
	mu.Unlock()
	save()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("persistenza morta per sempre: %v", err)
	}
}
