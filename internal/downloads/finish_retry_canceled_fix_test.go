package downloads

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A job that fails on its own (a source answering HTTP 500) writes its retry
// state after Cancel has committed: start's deferred wrapper reads ctx.Err()
// before stopLive cancels the job's ctx, so finish is called with
// canceled=false, and its 'scheduled' write lands on a blob Cancel already
// closed. dispatch reads scheduled, so the download the user canceled restarts
// after the backoff with the file recreated from zero — the very state the
// liveJob.stopped flag ("the job's own writes are too late") exists for.
// The clock hook parks finish exactly at that write, the window the real race
// opens in, until Cancel has committed (as streaming_pause_cancel_fix_test
// parks the pause loop at its resume write).
func TestFinishRetryAfterCancelDoesNotRevive_fix(t *testing.T) {
	e := newEnv(t)
	in := e.create(t, "p")
	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}

	base := time.Now()
	// Armed once the job is up: the next now() call is finish's retry write.
	var armed int32
	atWrite, release := make(chan struct{}), make(chan struct{})
	e.m.now = func() time.Time {
		if atomic.CompareAndSwapInt32(&armed, 1, 2) {
			close(atWrite)
			select {
			case <-release:
			case <-time.After(15 * time.Second):
			}
		}
		return base
	}
	var runs int32
	e.m.runJob = func(ctx context.Context, b *blob, upgrade bool) error {
		atomic.StoreInt32(&armed, 1)
		atomic.AddInt32(&runs, 1)
		return errors.New("playlist: HTTP 500")
	}

	e.m.dispatch(context.Background())
	<-atWrite // finish has already decided this is not a cancel: the write is due

	if err := e.m.Cancel("p", in.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	e.waitIdle(t)

	if b, _ := loadBlob(it.BlobID); b.Status != StatusCanceled {
		t.Fatalf("finish overwrote the canceled state with %q (scheduled_for=%d): the download revives after its retry delay",
			b.Status, b.ScheduledFor)
	}
	// Past the backoff nothing may pick it up again.
	e.m.now = func() time.Time { return base.Add(48 * time.Hour) }
	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if got := atomic.LoadInt32(&runs); got != 1 {
		t.Fatalf("the canceled download ran %d attempts, want the 1 the user canceled", got)
	}
	if b, _ := loadBlob(it.BlobID); b.Status != StatusCanceled {
		t.Fatalf("the canceled download is back in status %q", b.Status)
	}
}
