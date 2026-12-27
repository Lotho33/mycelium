package logometa

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// resetStoreState restores the package state after a test that replaced
// storePath() or left entries behind.
func resetStoreState(t *testing.T, orig func() string) {
	t.Helper()
	t.Cleanup(func() {
		mu.Lock()
		entries = map[string]*entry{}
		pending = map[string]bool{}
		dirty = false
		mu.Unlock()
		storePath = orig
	})
}

// A Forget() (factory reset / wipe plugin data) landing while save() writes —
// after the snapshot, before the rename — must not be undone: the rename would
// put back on disk exactly the measurements the wipe removed, and a restart
// before the next tick would bring the pre-wipe state back for good.
func TestFixSaveDoesNotUndoForget(t *testing.T) {
	start()

	path := filepath.Join(t.TempDir(), "logo_meta.json")
	const u = "http://plugin.example/logo.png"
	// What was on disk before the wipe.
	if err := os.WriteFile(path, []byte(`{"`+u+`":{"w":320,"h":90,"ha":"light","at":1798190768}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// save() calls storePath() right after mu.Unlock(): the exact window.
	// Forget() calls storePath() too, so the wipe must fire only once (a
	// sync.Once would deadlock: it holds its mutex while f runs).
	var wiped atomic.Bool
	origStorePath := storePath
	storePath = func() string {
		if !wiped.Swap(true) {
			Forget()
		}
		return path
	}
	resetStoreState(t, origStorePath)

	mu.Lock()
	entries = map[string]*entry{u: {Meta: Meta{W: 320, H: 90, Halo: "light"}, At: 1798190768}}
	dirty = true
	mu.Unlock()

	save()

	if data, err := os.ReadFile(path); err == nil {
		t.Fatalf("Forget() ha rimosso il file, ma il save() in volo l'ha riscritto: %s", data)
	}
	if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tmp orfano dopo uno snapshot scartato: %v", err)
	}
}

// A wipe must leave no logo measurements on disk, tmp included: a save()
// interrupted halfway leaves p+".tmp" behind otherwise.
func TestFixForgetRemovesTmpFile(t *testing.T) {
	start()

	path := filepath.Join(t.TempDir(), "logo_meta.json")
	origStorePath := storePath
	storePath = func() string { return path }
	resetStoreState(t, origStorePath)

	files := []string{path, path + ".tmp"}
	for _, f := range files {
		if err := os.WriteFile(f, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	Forget()

	for _, f := range files {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Forget() ha lasciato %s", f)
		}
	}
}
