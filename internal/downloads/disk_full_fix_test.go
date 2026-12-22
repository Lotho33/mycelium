package downloads

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A job whose fetch runs out of server space (the quota filled by something
// else, or the disk margin crossed mid-download) used to be classified as
// permanent: status failed, the work dir — and every segment already
// fetched — deleted, and the remaining attempts never used, so freeing space
// afterwards did not help. An interrupted job keeps its work dir and retries
// whatever the reason, so the space error must not be permanent either.
func TestDiskFullMidDownloadKeepsProgressAndRetries(t *testing.T) {
	e := newEnv(t)

	// 12 segments of 100 KB for a variant estimated at ~2.7 MB: a 4 MB quota
	// lets the job start, and 4 MB written into the downloads dir by "another
	// application" take the space away at the 10th segment.
	const segs, segSize, fillAt = 12, 100_000, 10
	media := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:VOD\n"
	for i := 0; i < segs; i++ {
		media += fmt.Sprintf("#EXTINF:2.0,\ns%d.ts\n", i)
	}
	media += "#EXT-X-ENDLIST\n"
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=854x480,CODECS=\"avc1.4d401f\"\n480/index.m3u8\n"

	intruder := filepath.Join(e.m.dir, "other-app.dat")
	var served atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "master.m3u8"):
			io.WriteString(w, master)
		case strings.HasSuffix(r.URL.Path, ".m3u8"):
			io.WriteString(w, media)
		default:
			if served.Add(1) == fillAt {
				_ = os.WriteFile(intruder, make([]byte, 4_000_000), 0o644) // the disk fills under the job
			}
			_, _ = w.Write(make([]byte, segSize))
		}
	}))
	defer up.Close()

	m := e.m
	m.resolve = func(context.Context, string, string, string) (Source, error) {
		return Source{URL: up.URL + "/master.m3u8", IsHLS: true}, nil
	}
	m.runJob = m.runBlob
	e.set("download_min_free_gb", "0")
	e.set("download_quota_gb", "0.004")

	base := time.Now()
	m.now = func() time.Time { return base }
	in := e.create(t, "p")
	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadBlob(it.BlobID)
	if err != nil {
		t.Fatal(err)
	}

	e.m.dispatch(context.Background())
	e.waitIdle(t)
	got, _ := e.m.Get("p", in.ID)
	if got.Status != StatusScheduled {
		t.Fatalf("status after a disk that filled mid-download %q, want %q: %+v", got.Status, StatusScheduled, got)
	}
	if !strings.Contains(got.Error, "spazio sul server esaurito") {
		t.Fatalf("the reason was lost: %q", got.Error)
	}
	if n := segmentFilesInWork(m, b.ID); n != fillAt {
		t.Fatalf("%d of the %d fetched segments left in the work dir", n, fillAt)
	}

	// Space freed: the next attempt resumes from the work dir (only the
	// missing segments are fetched) instead of starting over.
	_ = os.Remove(intruder)
	m.now = func() time.Time { return base.Add(24 * time.Hour) }
	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if again := served.Load(); again != fillAt+(segs-fillAt) {
		t.Fatalf("%d segment bodies served on the resume, want the %d missing ones only", again, segs-fillAt)
	}

	// And the attempts are used: the job only fails once they run out.
	for i := 3; i <= maxAttempts; i++ {
		e.waitIdle(t)
		m.now = func() time.Time { return base.Add(time.Duration(i) * 24 * time.Hour) }
		e.m.dispatch(context.Background())
		e.waitIdle(t)
	}
	b2, err := loadBlob(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b2.Attempts != maxAttempts {
		t.Fatalf("attempts used %d, want %d", b2.Attempts, maxAttempts)
	}
	if got, _ := e.m.Get("p", in.ID); got.Status != StatusFailed {
		t.Fatalf("status after %d attempts %q, want %q", maxAttempts, got.Status, StatusFailed)
	}
}

// segmentFilesInWork counts the segments a job has fetched into its work dir.
func segmentFilesInWork(m *Manager, blobID string) int {
	entries, err := os.ReadDir(m.workDir(blobID))
	if err != nil {
		return 0
	}
	n := 0
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".seg") {
			n++
		}
	}
	return n
}
