package downloads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// refusalSink keeps the probe's results from being optimised away.
var refusalSink int

// A refusal for lack of space asked AvailableBytes() twice: once for the
// comparison and once to build the message. Every call is a full WalkDir of
// the downloads dir, so one refusal over a large library walked it twice for
// a single number — and with the disk still full every queued job pays it
// again on each backoff attempt. One walk per refusal, like Usage() does with
// availableBytes(used). The periodic refresh in the segment loop is separate:
// it re-reads the disk on purpose (see disk_full_fix_test.go).
func TestSpaceRefusalWalksTheDownloadsDirOnce(t *testing.T) {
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
	e.set("download_quota_gb", "0.000001") // 1 KB: nothing fits, however small

	// Warm the options cache so the probe measures the refusal, not a plugin
	// resolve; the choice itself needs no audio/subtitle tracks.
	o, err := e.m.Options(context.Background(), "example", "s1", "p")
	if err != nil || !o.Available {
		t.Fatalf("options: %+v %v", o, err)
	}
	batch := BatchRequest{Owner: "p", PluginID: "example", Items: []ItemMeta{{StreamID: "s1"}},
		VariantID: o.Variants[0].ID}
	one := CreateRequest{Owner: "p", PluginID: "example", ItemMeta: ItemMeta{StreamID: "s1"},
		VariantID: o.Variants[0].ID}

	oneWalk := testing.AllocsPerRun(20, func() { refusalSink = int(e.m.usedBytes()) })
	perBatch := testing.AllocsPerRun(20, func() {
		_, _, err := e.m.CreateBatch(context.Background(), batch)
		refusalSink += len(fmt.Sprint(err))
	})
	perSingle := testing.AllocsPerRun(20, func() {
		_, err := e.m.Create(context.Background(), one)
		refusalSink += len(fmt.Sprint(err))
	})
	t.Logf("one usedBytes() walk: %.0f allocs, CreateBatch refusal: %.0f, Create refusal: %.0f",
		oneWalk, perBatch, perSingle)
	// A second walk is the bug; anything above one and a half walks is one.
	if perBatch > oneWalk*3/2 {
		t.Fatalf("CreateBatch refusal costs %.2f walks of the downloads dir (%.0f allocs vs %.0f for one walk)",
			perBatch/oneWalk, perBatch, oneWalk)
	}
	if perSingle > oneWalk*3/2 {
		t.Fatalf("Create refusal costs %.2f walks of the downloads dir (%.0f allocs vs %.0f for one walk)",
			perSingle/oneWalk, perSingle, oneWalk)
	}

	// Same refusal as before: unavailable, and it says how much was needed
	// and how much is free.
	_, _, err = e.m.CreateBatch(context.Background(), batch)
	var ua ErrUnavailable
	if !errors.As(err, &ua) {
		t.Fatalf("over-quota batch: %v", err)
	}
	if free := e.m.AvailableBytes(); !strings.Contains(ua.Reason, "spazio insufficiente") || !strings.Contains(ua.Reason, humanBytes(free)) {
		t.Fatalf("batch refusal reason %q does not report the free space (%s)", ua.Reason, humanBytes(free))
	}
	if _, err := e.m.Create(context.Background(), one); !errors.As(err, &ua) {
		t.Fatalf("over-quota create: %v", err)
	}
}
