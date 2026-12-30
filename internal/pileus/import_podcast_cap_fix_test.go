package pileus

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"mycelium/internal/managers"
)

// opmlOf writes n feeds with distinct addresses, so both the parser and the
// "La mia lista" table keep every one of them.
func opmlOf(prefix string, n int) []byte {
	var b strings.Builder
	b.WriteString(`<opml version="1.0"><body>`)
	for i := range n {
		fmt.Fprintf(&b, `<outline text="Show %s%d" xmlUrl="https://%s.it/%d/feed"/>`, prefix, i, prefix, i)
	}
	b.WriteString(`</body></opml>`)
	return []byte(b.String())
}

// The podcast cap is on the profile's list, not on one file: podcasts already
// queued in the same upload must count too, or AddToMyList's trim drops them
// silently after the job said it was done.
func TestImportPodcastCapCountsTheWholeUpload(t *testing.T) {
	setupImports(t)
	n, err := StartImport("anna", "yt", "pod", "", "", []ImportFile{
		{"uno.opml", opmlOf("uno", 300)},
		{"due.opml", opmlOf("due", 300)},
	})
	if err == nil {
		t.Fatalf("600 podcast in due file sono passati il tetto di %d: %d jobs in coda", managers.MyListMax, n)
	}
	if !strings.Contains(err.Error(), "troppi podcast") {
		t.Fatalf("errore inatteso: %v", err)
	}
	if got := len(ListImports()); got != 0 {
		t.Fatalf("%d importazioni in coda dopo un rifiuto", got)
	}
}

// The cap still lets an upload that fits.
func TestImportPodcastCapAllowsWhatFits(t *testing.T) {
	setupImports(t)
	n, err := StartImport("anna", "yt", "pod", "", "", []ImportFile{
		{"uno.opml", opmlOf("uno", 200)},
		{"due.opml", opmlOf("due", 200)},
	})
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	// waitImports gives up too soon for 400 podcasts to go one at a time.
	for range 20000 {
		imports.Lock()
		done := !imports.working
		imports.Unlock()
		if done {
			break
		}
		time.Sleep(4 * time.Millisecond)
	}
	mine, err := managers.DB.GetMyList("anna", "pod")
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 400 {
		t.Fatalf("%d podcast in lista, attenduti 400 (tetto %d)", len(mine), managers.MyListMax)
	}
}
