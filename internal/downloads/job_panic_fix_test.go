package downloads

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The job goroutine calls finish *after* runJob returns, so a panic anywhere in
// the job body (mux, ffmpeg tail, a progressTracker callback) never reached
// finish: core.SafeGo recovered it and the blob stayed 'running' with no job
// behind it. dispatch only starts queued/scheduled blobs and cleanup only
// removes expired ones plus old failed/canceled ones, so nothing ever picked it
// up again or freed its work dir — and usedBytes counts that dir in full, so the
// quota stayed taken and every later download was refused for lack of space.
func TestPanicInJobDoesNotHoldTheQuota(t *testing.T) {
	e := newEnv(t)
	base := time.Now()
	e.m.now = func() time.Time { return base }
	e.m.runJob = func(ctx context.Context, b *blob, upgrade bool) error {
		dir := e.m.workDir(b.ID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "0.seg"), []byte("segment"), 0o644); err != nil {
			return err
		}
		panic("injected job panic")
	}
	in := e.create(t, "p")

	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if got, _ := e.m.Get("p", in.ID); got.Status == StatusRunning {
		t.Fatalf("download left in status %q with no job running: dispatch never re-picks "+
			"it and cleanup never removes it, so the quota stays taken", StatusRunning)
	}

	// The attempts have to run out: the work dir goes with the last one and the
	// quota comes back.
	for i := 2; i <= maxAttempts; i++ {
		e.m.now = func() time.Time { return base.Add(time.Duration(i) * 24 * time.Hour) }
		e.m.dispatch(context.Background())
		e.waitIdle(t)
		e.m.cleanup()
	}
	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadBlob(it.BlobID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != StatusFailed {
		t.Fatalf("status after %d panicked attempts %q, want %q", maxAttempts, b.Status, StatusFailed)
	}
	if _, err := os.Stat(e.m.workDir(b.ID)); !os.IsNotExist(err) {
		t.Fatalf("work dir of a dead job still on disk: %v", err)
	}
	if used := e.m.usedBytes(); used != 0 {
		t.Fatalf("%d bytes of a dead job still hold the quota", used)
	}
}
