package downloads

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// The dashboard pushes an SSE topic when the body of a section's GET handler
// changes (internal/api/admin_events.go: snapshotHash over listDownloadsAdmin).
// A finished download puts a signed link in that body, and a link minted with
// exp = now+fileURLTTL differs on every render: the "downloads" topic is pushed
// on every tick, forever, as long as one download is completed. Two renders
// seconds apart must give the same link.
func TestCompletedDownloadLinkIsStableBetweenRenders(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // :memory: means one DB per connection
	prevDB := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() {
		db.Close()
		managers.DB = prevDB
	})
	SetSignKey([]byte("master"))
	t.Cleanup(func() { SetSignKey(nil) })

	m, err := Init(t.TempDir(), func(context.Context, string, string, string) (Source, error) {
		return Source{}, errors.New("resolver must not run")
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := managers.DB.Exec(`INSERT INTO dl_blobs(blob_id, dedupe_key, plugin_id, stream_id, owner_id, status, created_at, completed_at)
		VALUES('blob1', 'k', 'example', 's1', 'anna', 'completed', 1764000000, 1764000000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := managers.DB.Exec(`INSERT INTO dl_items(download_id, blob_id, owner_id, title, created_at)
		VALUES('item-a', 'blob1', 'anna', 'Ep 1', 1764000000)`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.finalPath("blob1"), []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}

	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return at }

	first, err := m.Get("anna", "item-a")
	if err != nil {
		t.Fatal(err)
	}
	if first.FilePath == "" {
		t.Fatal("completed download has no file link")
	}
	// The watcher renders the section again on the next tick, nothing changed.
	at = at.Add(1500 * time.Millisecond)
	second, err := m.Get("anna", "item-a")
	if err != nil {
		t.Fatal(err)
	}
	if second.FilePath != first.FilePath {
		t.Fatalf("link changed with no change: %s, then %s", first.FilePath, second.FilePath)
	}

	// Whatever the hour of the day, the link must stay valid for the whole TTL.
	for _, h := range []int{0, 12, 23} {
		at = time.Date(2026, 12, 25, h, 59, 59, 0, time.UTC)
		in, err := m.Get("anna", "item-a")
		if err != nil {
			t.Fatal(err)
		}
		q, err := url.Parse(in.FilePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ok := verifyFileQuery(q.Query(), at); !ok {
			t.Fatalf("link minted at %v refused at the same instant", at)
		}
		if _, _, ok := verifyFileQuery(q.Query(), at.Add(fileURLTTL)); !ok {
			t.Fatalf("link minted at %v expired before %v", at, at.Add(fileURLTTL))
		}
	}

	// The expiry still rotates across a day: a constant exp would keep every
	// link alive forever, which is what the signature exists to prevent.
	at = time.Date(2026, 12, 25, 23, 59, 59, 0, time.UTC)
	before, err := m.Get("anna", "item-a")
	if err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Second)
	after, err := m.Get("anna", "item-a")
	if err != nil {
		t.Fatal(err)
	}
	if before.FilePath == after.FilePath {
		t.Fatal("the link never rotates")
	}
}
