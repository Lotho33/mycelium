package downloads

import (
	"context"
	"os"
	"strings"
	"testing"
)

// A Cancel landing between the mux's rename and the job's completed write
// used to leave a completed blob with file_bytes but no file: no link to
// serve, and the profile stuck with the broken entry instead of a fresh
// download. The stub reproduces the real runBlob tail (write part → rename
// → stat → setBlob completed, with no ctx check in between); Cancel arrives
// inside the window.
func TestCancelRaceCompletedWithoutFile(t *testing.T) {
	e := newEnv(t)
	inWindow := make(chan struct{}, 1)
	release := make(chan struct{})
	e.m.runJob = func(ctx context.Context, b *blob, upgrade bool) error {
		part, final := e.m.partPath(b.ID), e.m.finalPath(b.ID)
		if err := os.WriteFile(part, []byte(strings.Repeat("x", 4096)), 0o644); err != nil {
			return err
		}
		if err := os.Rename(part, final); err != nil {
			return err
		}
		_ = os.RemoveAll(e.m.workDir(b.ID))
		var size int64
		if fi, err := os.Stat(final); err == nil {
			size = fi.Size()
		}
		select { // the job sits in the rename→completed window; Cancel lands here
		case inWindow <- struct{}{}:
		default:
		}
		<-release
		setBlob(b.ID, `status=?, progress=1, file_bytes=?, completed_at=?, error=''`,
			StatusCompleted, size, e.m.now().Unix())
		return nil
	}
	withMedia := func(r *CreateRequest) { r.MediaID = "ep-1" }
	in := e.create(t, "p", withMedia)
	e.m.dispatch(context.Background())
	<-inWindow
	if err := e.m.Cancel("p", in.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	e.waitIdle(t)

	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadBlob(it.BlobID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != StatusCanceled {
		t.Fatalf("status after the cancel race %q, want %q", b.Status, StatusCanceled)
	}
	if fileExists(e.m.finalPath(b.ID)) {
		t.Fatal("file left behind after the cancel")
	}
	if got, _ := e.m.Get("p", in.ID); got.FilePath != "" {
		t.Fatal("a download with no file offered a link")
	}
	// The canceled entry must not block a new request for the same content.
	if again := e.create(t, "p", withMedia); again.ID == in.ID {
		t.Fatal("the canceled download blocked a new request")
	}
}
