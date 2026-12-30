package downloads

import (
	"context"
	"testing"
	"time"
)

// recentBytesPerSec reads completed_at-started_at of finished blobs. An upgrade
// attempt that finds nothing better leaves completed_at alone, so its claim must
// leave started_at alone too, or the blob drops out of the average.
func TestUpgradeAttemptKeepsDownloadSpeedSample(t *testing.T) {
	e := newEnv(t)
	e.better = false
	in := e.create(t, "p")
	e.waitStatus(t, "p", in.ID, StatusCompleted)
	id := blobOfItem(t, e, in)
	done := e.m.now().Add(-time.Hour).Unix()
	setBlob(id, `upgrade=1, upgrade_next=?, file_bytes=1000, started_at=?, completed_at=?`, done, done-10, done)
	if got := recentBytesPerSec(false); got != 100 {
		t.Fatalf("speed before the upgrade = %d, want 100", got)
	}
	if !e.m.start(context.Background(), upgradeSnapshot(t, e), true) {
		t.Fatal("start refused an upgradable blob")
	}
	e.waitIdle(t)
	if got := recentBytesPerSec(false); got != 100 {
		t.Fatalf("speed after a fruitless upgrade = %d, want 100", got)
	}
}
