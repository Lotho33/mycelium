package pileus

import (
	"context"
	"sync"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// timingPlugin notes the moment the plugin is asked to search. docs/plugin-sdk.md
// promises a plugin one search_items call every 1.5 s during a songs import
// (importPause), so no two calls may come closer than that.
type timingPlugin struct {
	PipelineProvider
	mu    sync.Mutex
	calls []time.Time
}

func (p *timingPlugin) Search(_ context.Context, _ string, _ int, _ map[string]string) ([]*gen.CatalogItem, bool, error) {
	p.mu.Lock()
	p.calls = append(p.calls, time.Now())
	p.mu.Unlock()
	return nil, false, nil // nothing found: findSong looks again with the words of the song
}

// The second search of findSong is a search_items call like any other: the
// plugin is entitled to the pause the SDK documents between two of them.
func TestFixSecondSearchWaitsTheWholePause(t *testing.T) {
	setupImports(t)
	p := &timingPlugin{}
	importBackend = func(string) (PipelineProvider, error) { return p, nil }
	importPause = 300 * time.Millisecond
	csv := "Track URI,Track Name,Album Name,Artist Name(s),Duration (ms)\r\n" +
		"spotify:9,Nessuna,Nulla,Chiunque,100000\r\n"
	if _, err := StartImport("anna", "yt", "", "", "", []ImportFile{{"Mia.csv", []byte(csv)}}); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return imports.jobs[0].State == importDone })
	p.mu.Lock()
	calls := len(p.calls)
	gap := time.Duration(-1)
	if calls > 1 {
		gap = p.calls[1].Sub(p.calls[0])
	}
	p.mu.Unlock()
	if calls != 2 {
		t.Fatalf("search_items calls: %d", calls)
	}
	if gap < importPause {
		t.Fatalf("search_items calls: 2, gap between the first two: %v; findSong asks the plugin to "+
			"search again after half of the %v the SDK documents (\"One call every 1.5 s\")", gap, importPause)
	}
}
