package downloads

import (
	"context"
	"testing"
	"time"
)

// dispatch and dispatchAudio snapshot the due blobs and then walk them row by
// row, so a Cancel committed after the SELECT is invisible to windowClosed: it
// writes 'scheduled' over the state the user just committed, and the download
// Cancel had closed — files already removed — is back in the queue to run again
// from zero at the next window. The window lookup and the audio lane's hold
// lock sit between the SELECT and that write, which is where the race opens.
// Every other writer claims its row conditionally (start, finish's retry,
// finishUpgrade); this one did not. The snapshot is reproduced with the query
// the video lane runs and the cancel lands before windowClosed is called (as in
// start_status_recheck_fix_test.go).
func TestWindowClosedAfterCancelDoesNotRevive_fix(t *testing.T) {
	e := newEnv(t)
	noon := time.Date(2026, 9, 29, 12, 0, 0, 0, time.Local) // outside the plugin's 02:00-07:00 window
	e.m.now = func() time.Time { return noon }
	in := e.create(t, "p", func(r *CreateRequest) { r.UsePreferredHours = true })
	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A windowed blob that a retry left due while its window is closed: the
	// state finish's retry write produces, and the one windowClosed exists for.
	setBlob(it.BlobID, `status=?, scheduled_for=?`, StatusScheduled, noon.Unix())
	snapshot := blobsWhere(`raw=0 AND status IN ('queued','scheduled') AND scheduled_for<=? ORDER BY created_at LIMIT 20`, noon.Unix())
	if len(snapshot) != 1 {
		t.Fatalf("expected the due windowed blob in dispatch's snapshot, got %d", len(snapshot))
	}
	if err := e.m.Cancel("p", in.ID); err != nil {
		t.Fatal(err)
	}
	e.m.windowClosed(snapshot[0], noon, windowCache{})
	e.waitIdle(t)

	if b, _ := loadBlob(it.BlobID); b.Status != StatusCanceled {
		t.Fatalf("windowClosed wrote the row although the blob is canceled: status %q (scheduled_for=%d) — the user's cancel is undone", b.Status, b.ScheduledFor)
	}
	// At the next window nothing may pick it up again: its files are gone, so a
	// restart would consume bandwidth and disk after an explicit cancel.
	e.m.now = func() time.Time { return time.Date(2026, 9, 30, 2, 30, 0, 0, time.Local) }
	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if got := e.runCount(); got != 0 {
		t.Fatalf("the canceled download ran %d job(s), want 0", got)
	}
	if b, _ := loadBlob(it.BlobID); b.Status != StatusCanceled {
		t.Fatalf("the canceled download is back in status %q", b.Status)
	}
}
