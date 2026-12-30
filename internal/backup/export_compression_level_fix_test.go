package backup

import (
	"archive/zip"
	"bytes"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// exportPayload is a few MB of backup-shaped data: repetitive records around
// random identifiers, like a database snapshot or a plugin's JSON.
func exportPayload(n int) []byte {
	r := rand.New(rand.NewSource(7))
	var b bytes.Buffer
	b.Grow(n)
	for b.Len() < n {
		fmt.Fprintf(&b, `{"device_id":"d%08x","label":"Living Room TV","token":"%016x","revoked_at":null,"created_at":1767340800},`, r.Uint32(), r.Uint64())
	}
	return b.Bytes()[:n]
}

// fastestOf runs build n times and keeps the quickest, so a scheduling hiccup
// on one run doesn't move the measurement.
func fastestOf(n int, build func() time.Duration) time.Duration {
	best := time.Duration(1<<63 - 1)
	for range n {
		if d := build(); d < best {
			best = d
		}
	}
	return best
}

// The export is built inside the admin's request (api.exportBackupHandler), so
// its wall time is what the admin waits for, and nearly all of it is deflate:
// writeArchive registered the ZIP compressor at flate.BestCompression, which
// spends several times the default level's CPU per byte for a couple of
// percent less output. The archive is measured here against the same entry
// compressed at flate.DefaultCompression: before the fix it pays the whole
// BestCompression tax (~4×), after the fix the two are the same work.
func TestExportCompressionIsNotMaxLevel(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() { core.BasePath, managers.DB = oldBase, oldDB })
	core.BasePath = t.TempDir()
	managers.DB = nil // no database snapshot: the payload is what is measured

	payload := exportPayload(4 << 20)
	write(t, filepath.Join(core.AppPath("data", "avatars"), "payload.json"), string(payload))

	prod := fastestOf(3, func() time.Duration {
		var out bytes.Buffer
		start := time.Now()
		if err := writeArchive(&out); err != nil {
			t.Fatalf("writeArchive: %v", err)
		}
		return time.Since(start)
	})

	ref := fastestOf(3, func() time.Duration {
		var out bytes.Buffer
		zw := zip.NewWriter(&out)
		w, err := zw.CreateHeader(&zip.FileHeader{Name: dirAvatars + "payload.json", Method: zip.Deflate, Modified: time.Now()})
		if err != nil {
			t.Fatalf("create header: %v", err)
		}
		start := time.Now()
		if _, err := w.Write(payload); err != nil {
			t.Fatalf("write entry: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("close zip: %v", err)
		}
		return time.Since(start)
	})

	t.Logf("writeArchive %v vs default-level entry %v → %.2f×", prod, ref, float64(prod)/float64(ref))
	if prod > 2*ref {
		t.Errorf("export compression pays the BestCompression tax: %v vs %v (%.2f× the default level)", prod, ref, float64(prod)/float64(ref))
	}
}
