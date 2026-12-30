package downloads

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// usageSink keeps the probe's results from being optimised away.
var usageSink int64

// Usage() is the dashboard / SSE "downloads" topic's per-tick cost: it asked
// usedBytes() directly and then again inside AvailableBytes(), so every call
// walked the downloads dir twice (a stat per file). One walk per call is the
// fix; the values it returns must not change.
func TestUsageWalksTheDownloadsDirOnce(t *testing.T) {
	e := newEnv(t)
	const files = 400 // a library of a few hundred files
	blob := make([]byte, 1024)
	for i := 0; i < files; i++ {
		sub := filepath.Join(e.m.dir, fmt.Sprintf("job-%02d", i%8))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("%03d.mkv.part", i)), blob, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	oneWalk := testing.AllocsPerRun(20, func() { usageSink = e.m.usedBytes() })
	perUsage := testing.AllocsPerRun(20, func() {
		q, u, a := e.m.Usage()
		usageSink = q + u + a
	})
	t.Logf("one usedBytes() walk: %.0f allocs, one Usage(): %.0f allocs (x%.2f)",
		oneWalk, perUsage, perUsage/oneWalk)
	// A second walk is the bug; anything above one and a half walks is one.
	if perUsage > oneWalk*3/2 {
		t.Fatalf("Usage() costs %.2f walks of the downloads dir (%.0f allocs vs %.0f for one walk)",
			perUsage/oneWalk, perUsage, oneWalk)
	}

	// Same numbers as before the fix: used is the walk, available is the
	// smaller of the quota headroom and the disk's free space.
	quota, used, avail := e.m.Usage()
	if quota != quotaBytes() {
		t.Fatalf("Usage() quota=%d, quotaBytes()=%d", quota, quotaBytes())
	}
	if used != e.m.usedBytes() {
		t.Fatalf("Usage() used=%d, a fresh walk says %d", used, e.m.usedBytes())
	}
	if avail != e.m.AvailableBytes() {
		t.Fatalf("Usage() available=%d, AvailableBytes()=%d", avail, e.m.AvailableBytes())
	}
	if want := quotaBytes() - used; avail > want {
		t.Fatalf("available=%d above the quota headroom %d", avail, want)
	}

	// AvailableBytes() itself must keep measuring per call: a running job's
	// segment loop re-reads it to notice the disk filling up underneath it.
	before := e.m.AvailableBytes()
	if err := os.WriteFile(filepath.Join(e.m.dir, "grown.mkv"), make([]byte, 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if after := e.m.AvailableBytes(); after >= before {
		t.Fatalf("AvailableBytes() did not see 4 MB written after it: %d -> %d", before, after)
	}
}
