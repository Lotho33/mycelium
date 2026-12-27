package downloads

import (
	"context"
	"testing"
)

// dispatch snapshots the due blobs and only then calls start for each one, so a
// Cancel/Delete committed inside that window is invisible to start: it checks
// the in-memory live map, finds nothing (the job had not been registered yet),
// and writes running over the state the user just committed. The snapshot is
// reproduced here with the same query dispatch runs, and the cancel/delete lands
// before start is called.
func TestStartWithoutStatusRecheck_ResurrectsCanceledDownload(t *testing.T) {
	e := newEnv(t)
	in := e.create(t, "p")
	snapshot := blobsWhere(`status IN ('queued','scheduled') AND scheduled_for<=? ORDER BY created_at LIMIT 20`, e.m.now().Unix())
	if len(snapshot) != 1 {
		t.Fatalf("expected the queued blob in dispatch's snapshot, got %d", len(snapshot))
	}
	if err := e.m.Cancel("p", in.ID); err != nil {
		t.Fatal(err)
	}
	e.m.start(context.Background(), snapshot[0], false)
	e.waitIdle(t)

	b, err := loadBlob(snapshot[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != StatusCanceled {
		t.Fatalf("canceled download resurrected: status=%q (start never re-checks the DB status)", b.Status)
	}
	if fileExists(e.m.finalPath(b.ID)) {
		t.Fatal("the canceled download left its file on disk")
	}
	if n := e.runCount(); n != 0 {
		t.Fatalf("the canceled download ran a job %d time(s)", n)
	}
}

// With Delete the dl_blobs row is gone too, so a job started from the stale
// snapshot creates a final file no dl_blobs row owns: cleanup walks dl_blobs
// only, recoverAfterRestart only requeues running/paused rows, so the bytes are
// counted against the quota forever.
func TestStartWithoutStatusRecheck_DeletedBlobOrphansFile(t *testing.T) {
	e := newEnv(t)
	in := e.create(t, "p")
	snapshot := blobsWhere(`status IN ('queued','scheduled') AND scheduled_for<=? ORDER BY created_at LIMIT 20`, e.m.now().Unix())
	if len(snapshot) != 1 {
		t.Fatalf("expected the queued blob in dispatch's snapshot, got %d", len(snapshot))
	}
	if err := e.m.Delete("p", in.ID); err != nil {
		t.Fatal(err)
	}
	e.m.start(context.Background(), snapshot[0], false)
	e.waitIdle(t)

	id := snapshot[0].ID
	if _, err := loadBlob(id); err == nil {
		t.Fatal("the blob came back after Delete")
	}
	if exists := fileExists(e.m.finalPath(id)); exists || e.m.usedBytes() != 0 {
		t.Fatalf("orphan file for a deleted blob: exists=%v usedBytes=%d (cleanup walks dl_blobs only, so nothing ever reclaims it)",
			exists, e.m.usedBytes())
	}
}
