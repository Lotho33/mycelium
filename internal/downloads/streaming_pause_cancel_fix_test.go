package downloads

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A Cancel landing while the streaming-pause loop is about to resume used to be
// overwritten by the loop's own "back to running" write: the blob kept a
// non-terminal status with no job behind it, so dispatch never picked it up
// again, cleanup never removed it, and a restart requeued a download the user
// had canceled. The loop only re-reads its condition on its 5s tick, so the
// hook parks it right there — the instant the resume write is due — until
// Cancel has committed the canceled state.
func TestCancelWhilePauseLoopResumes_fix(t *testing.T) {
	e := newEnv(t)
	in := e.create(t, "p", func(r *CreateRequest) { r.MediaID = "ep-1" })
	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}

	atRecheck, releaseCh := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	defer release() // never leave the job parked on a failed run

	var checks int32
	prevStreaming := streamingActive
	streamingActive = func() bool {
		if !e.streaming.Load() {
			return false
		}
		if atomic.AddInt32(&checks, 1) == 1 {
			return true // still watching: the job pauses
		}
		select { // the tick: the loop is about to decide whether to resume
		case atRecheck <- struct{}{}:
		default:
		}
		select {
		case <-releaseCh:
		case <-time.After(15 * time.Second):
		}
		return false // watching stopped: the loop resumes
	}
	t.Cleanup(func() { streamingActive = prevStreaming })

	enter := make(chan struct{})
	e.m.runJob = func(ctx context.Context, b *blob, upgrade bool) error {
		<-enter
		if err := e.m.waitWhileStreaming(ctx, b.ID); err != nil {
			return err
		}
		if ctx.Err() != nil { // a canceled job stops at the next segment
			return ctx.Err()
		}
		if err := os.WriteFile(e.m.finalPath(b.ID), []byte(strings.Repeat("x", 4096)), 0o644); err != nil {
			return err
		}
		setBlob(b.ID, `status=?, progress=1, file_bytes=4096, completed_at=?`, StatusCompleted, e.m.now().Unix())
		return nil
	}

	e.m.dispatch(context.Background()) // nobody watching yet, so the job starts
	e.streaming.Store(true)            // someone starts watching: the job pauses
	close(enter)

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if b, _ := loadBlob(it.BlobID); b != nil && b.Status == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the blob never reached %q", want)
	}
	waitFor(StatusPaused)
	select {
	case <-atRecheck:
	case <-time.After(10 * time.Second):
		t.Fatal("the pause loop never re-checked its condition")
	}
	if err := e.m.Cancel("p", in.ID); err != nil {
		t.Fatal(err)
	}
	release()
	e.waitIdle(t)

	if b, _ := loadBlob(it.BlobID); b.Status != StatusCanceled {
		t.Fatalf("a canceled download was left in status %q with no job", b.Status)
	}
	e.m.mu.Lock()
	_, live := e.m.live[it.BlobID]
	e.m.mu.Unlock()
	if live {
		t.Fatal("a canceled download still has a live job")
	}
	e.m.recoverAfterRestart()
	if b, _ := loadBlob(it.BlobID); b.Status != StatusCanceled {
		t.Fatalf("a canceled download was requeued to %q after a restart", b.Status)
	}
}
