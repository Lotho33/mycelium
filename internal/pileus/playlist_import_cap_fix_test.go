package pileus

import (
	"context"
	"fmt"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// hugePagesPlugin answers every Browse with a full page of songs and HasMore,
// so the link walk would go on for importMaxPages if the track cap were not a
// hard limit.
type hugePagesPlugin struct {
	PipelineProvider
	calls int
}

func (f *hugePagesPlugin) Browse(_ context.Context, _ string, _ int) (*gen.BrowseResponse, error) {
	f.calls++
	items := make([]*gen.CatalogItem, 0, 1500)
	for range 1500 {
		items = append(items, song(fmt.Sprintf("s%d", f.calls*1500-len(items)), "Titolo", "A", "200"))
	}
	return &gen.BrowseResponse{Items: items, HasMore: true}, nil
}

// Once importMaxTracks songs are in hand, later pages can add nothing: walking
// them costs RPCs to a site that blocks fast askers, and a pause each.
func TestAuditLinkImportKeepsFetchingAfterCap(t *testing.T) {
	setupImports(t)
	f := &hugePagesPlugin{}
	j := &importJob{ProfileID: "anna", PluginID: "yt", Name: "Mia", Link: "https://m/1"}
	if err := importFromLink(context.Background(), f, j); err != nil {
		t.Fatal(err)
	}
	if len(j.Entries) != importMaxTracks {
		t.Fatalf("entries %d, cap %d", len(j.Entries), importMaxTracks)
	}
	if want := 2; f.calls != want {
		t.Fatalf("Browse called %d times for a playlist that filled the cap in %d pages", f.calls, want)
	}
}
