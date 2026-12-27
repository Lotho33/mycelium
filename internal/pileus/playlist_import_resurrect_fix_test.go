package pileus

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"

	"mycelium/internal/managers"
)

// gatePlugin holds every search until the test lets it through, so the window
// SearchImport leaves without the lock is deterministic.
type gatePlugin struct {
	PipelineProvider
	entered, release chan struct{}
	once             sync.Once
}

func (g *gatePlugin) Search(_ context.Context, q string, _ int, _ map[string]string) ([]*gen.CatalogItem, bool, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return []*gen.CatalogItem{song("alba", "Albachiara", "Vasco Rossi", "246")}, false, nil
}

// storeImportJob puts a finished job in the list, stored as it is after a
// restart or a hand choice.
func storeImportJob(t *testing.T, id, profileID string) *importJob {
	t.Helper()
	j := &importJob{ID: id, ProfileID: profileID, PluginID: "yt", Kind: importKindSongs,
		Name: "Mia", State: importDone, CreatedAt: time.Now().Unix(),
		Entries: []ImportEntry{{State: entryDoubt, importTrack: importTrack{Title: "Albachiara", Artist: "Vasco Rossi"}}}}
	imports.Lock()
	imports.jobs = append(imports.jobs, j)
	j.save()
	imports.Unlock()
	return j
}

func gateSearch(t *testing.T) *gatePlugin {
	t.Helper()
	g := &gatePlugin{entered: make(chan struct{}), release: make(chan struct{})}
	importBackend = func(string) (PipelineProvider, error) { return g, nil }
	return g
}

func TestAuditSearchImportResurrectsAClosedImport(t *testing.T) {
	setupImports(t)
	g := gateSearch(t)
	j := storeImportJob(t, "chiusa", "anna")

	errc := make(chan error, 1)
	go func() { errc <- SearchImport(context.Background(), j.ID, 0, "albachiara") }()
	<-g.entered // the search is running, the job is not under the lock
	if err := CloseImport(j.ID); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	if err := <-errc; err != nil && !errors.Is(err, ErrNoImport) {
		t.Fatalf("SearchImport on a closed import: %v", err)
	}
	if b, _ := managers.DB.ListPlaylistImports(); len(b) != 0 {
		t.Fatalf("the closed import is stored again: %d rows", len(b))
	}
	LoadPlaylistImports() // what comes back after a restart
	if l := ListImports(); len(l) != 0 {
		t.Fatalf("the closed import is back in the list: %+v", l)
	}
}

func TestAuditSearchImportResurrectsADeletedProfileImport(t *testing.T) {
	setupImports(t)
	g := gateSearch(t)
	j := storeImportJob(t, "profilo", "anna")

	errc := make(chan error, 1)
	go func() { errc <- SearchImport(context.Background(), j.ID, 0, "albachiara") }()
	<-g.entered
	if err := deletePlaylistsForOwner("anna"); err != nil { // profile deleted
		t.Fatal(err)
	}
	close(g.release)
	if err := <-errc; err != nil && !errors.Is(err, ErrNoImport) {
		t.Fatalf("SearchImport on a deleted profile's import: %v", err)
	}
	if b, _ := managers.DB.ListPlaylistImports(); len(b) != 0 {
		t.Fatalf("an import of a deleted profile survives: %d rows", len(b))
	}
	LoadPlaylistImports()
	if l := ListImports(); len(l) != 0 {
		t.Fatalf("the deleted profile's import is back in the list: %+v", l)
	}
}
