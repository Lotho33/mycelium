package downloads

import (
	"context"
	"testing"
	"time"
)

// dispatch takes a snapshot of the blobs to upgrade (status='completed' AND
// upgrade=1 AND upgrade_next>0) and only then calls start for each one, so a
// Delete committing inside that window is invisible to start. The queued path
// claims its row with a conditional write, which makes start give up on a blob
// that is gone; the upgrade path had no claim at all, so the job muxed, renamed
// <id>.up.mkv.part to <id>.mkv and finishUpgrade found no row to report on: a
// final file no dl_blobs row owns, counted by usedBytes() forever (cleanup
// walks dl_blobs, recoverAfterRestart only globs *.part).
func TestUpgradeStartWithoutClaim_OrphansFileAfterDelete(t *testing.T) {
	e := newEnv(t)
	e.better = true // the upgrade job finds something better and writes the file
	in := e.create(t, "p")
	e.waitStatus(t, "p", in.ID, StatusCompleted)
	id := blobOfItem(t, e, in)
	// What planUpgrade leaves behind on a finished file: an upgrade due now.
	setBlob(id, `upgrade=1, upgrade_next=?`, e.m.now().Add(-time.Hour).Unix())

	due := upgradeSnapshot(t, e)
	if err := e.m.Delete("p", in.ID); err != nil {
		t.Fatal(err)
	}
	before := e.runCount()
	e.m.start(context.Background(), due, true)
	e.waitIdle(t)

	if _, err := loadBlob(id); err == nil {
		t.Fatal("the blob came back after Delete")
	}
	if exists := fileExists(e.m.finalPath(id)); exists {
		t.Fatalf("orphan file %s: no dl_blobs row owns it", e.m.finalPath(id))
	}
	if n := e.runCount() - before; n != 0 {
		t.Fatalf("the deleted blob ran an upgrade job %d time(s)", n)
	}
	e.m.cleanup()
	e.m.recoverAfterRestart()
	if used := e.m.usedBytes(); used != 0 {
		t.Fatalf("orphan bytes counted against the quota: usedBytes=%d after cleanup() and recoverAfterRestart()", used)
	}
}

// An upgrade whose blob is still upgradable must keep running: the claim added
// for the deleted case must not become a reason to skip the job.
func TestUpgradeStartStillRunsWhileBlobIsUpgradable(t *testing.T) {
	e := newEnv(t)
	e.better = true
	in := e.create(t, "p")
	e.waitStatus(t, "p", in.ID, StatusCompleted)
	id := blobOfItem(t, e, in)
	setBlob(id, `upgrade=1, upgrade_next=?`, e.m.now().Add(-time.Hour).Unix())

	due := upgradeSnapshot(t, e)
	before := e.runCount()
	if !e.m.start(context.Background(), due, true) {
		t.Fatal("start refused an upgradable blob")
	}
	e.waitIdle(t)

	cur, err := loadBlob(id)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Upgrade || cur.UpgradeNext != 0 {
		t.Fatalf("upgrade not finished: upgrade=%v upgrade_next=%d", cur.Upgrade, cur.UpgradeNext)
	}
	if !fileExists(e.m.finalPath(id)) {
		t.Fatal("the upgraded file is gone")
	}
	if n := e.runCount() - before; n != 1 {
		t.Fatalf("upgrade job ran %d time(s), want 1", n)
	}
}

// blobOfItem is the blob backing a download.
func blobOfItem(t *testing.T, e *env, in *Info) string {
	t.Helper()
	it, err := loadItem(in.Owner, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	return it.BlobID
}

// upgradeSnapshot is the query dispatch runs to pick the upgrades due now.
func upgradeSnapshot(t *testing.T, e *env) *blob {
	t.Helper()
	rows := blobsWhere(`status='completed' AND upgrade=1 AND upgrade_next>0 AND upgrade_next<=? ORDER BY upgrade_next LIMIT 5`, e.m.now().Unix())
	if len(rows) != 1 {
		t.Fatalf("expected the upgrading blob in dispatch's snapshot, got %d", len(rows))
	}
	return rows[0]
}
