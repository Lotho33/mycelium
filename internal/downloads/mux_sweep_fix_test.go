package downloads

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mux deletes every segment once ffmpeg is keepBehind seconds past it. That
// pass must sweep each input's resources with a monotone cursor, not rescan
// them all on every ffmpeg progress line: a 2 h film of 4 s segments has ~1800
// segments and ~7200 lines, and a rescan costs one unlink attempt per segment
// per line (~6.5M syscalls, tens of seconds of dead work per job). The test
// drives the real mux with a fake ffmpeg emitting one line per segment, times
// it against the nested scan mux used to run, and checks what stays on disk.
func TestMuxSweepIsNotRescannedPerProgressLine(t *testing.T) {
	const (
		segDur     = 6.0  // seconds per segment
		nSeg       = 800  // ~80 min of content
		keyAt      = 400  // a second EXT-X-KEY, mid-playlist
		keepBehind = 30.0 // mux's keepBehind
	)
	e := newEnv(t)
	in := e.create(t, "prof")
	it, err := loadItem("", in.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadBlob(it.BlobID)
	if err != nil {
		t.Fatal(err)
	}

	// One video input localized the way loadInput does: the key, the init
	// section and the segments interleaved, in playlist order.
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	pl.WriteString("#EXT-X-KEY:METHOD=AES-128,URI=\"https://h/k0\"\n")
	pl.WriteString("#EXT-X-MAP:URI=\"https://h/init.mp4\"\n")
	for i := 0; i < nSeg; i++ {
		if i == keyAt {
			pl.WriteString("#EXT-X-KEY:METHOD=AES-128,URI=\"https://h/k1\"\n")
		}
		pl.WriteString(fmt.Sprintf("#EXTINF:%.3f,\nseg-%d.ts\n", segDur, i))
	}
	pl.WriteString("#EXT-X-ENDLIST\n")

	work := t.TempDir()
	li := &localInput{ffInput: ffInput{Kind: "video"}, remoteURL: "https://h/v.m3u8", prefix: "i0"}
	text, res := ParseMedia(pl.String(), li.remoteURL).Localize(li.prefix, li.remoteURL)
	li.res = res
	li.URL = filepath.Join(work, li.prefix+".m3u8")
	if err := os.WriteFile(li.URL, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	locals := []*localInput{li}
	writeFiles := func() {
		for _, r := range res {
			if err := os.WriteFile(filepath.Join(work, r.Name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	lines := make([]float64, 0, nSeg)
	for i := 1; i <= nSeg; i++ {
		lines = append(lines, float64(i)*segDur)
	}

	// Baseline: one full scan of every resource per progress line, on the same
	// files, as the pre-fix mux did.
	writeFiles()
	start := time.Now()
	for _, outSec := range lines {
		for _, l := range locals {
			for _, r := range l.res {
				if r.Kind == "segment" && r.End > 0 && r.End < outSec-keepBehind {
					_ = os.Remove(filepath.Join(work, r.Name))
				}
			}
		}
	}
	baseline := time.Since(start)

	// A fake ffmpeg: one progress line per segment, up to the end.
	ff := filepath.Join(t.TempDir(), "fake-ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\ni=1\nwhile [ \"$i\" -le %d ]; do\n"+
		"\tprintf 'out_time_us=%%d\\ntotal_size=1\\nprogress=continue\\n' \"$((i*%d))\"\n\ti=$((i+1))\ndone\nexit 0\n",
		nSeg, int64(segDur*1e6))
	if err := os.WriteFile(ff, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFiles() // the same files again, for the mux under test
	e.m.ffmpeg = ff
	start = time.Now()
	if err := e.m.mux(context.Background(), b, locals, work, filepath.Join(work, "out.mkv"), float64(nSeg)*segDur, 0, false); err != nil {
		t.Fatal(err)
	}
	got := time.Since(start)

	// Semantics: keys and the init section stay, and so do the segments ffmpeg
	// hasn't reached yet; everything it is past is gone — including the
	// segments after the mid-playlist key.
	last := lines[len(lines)-1]
	entries, _ := os.ReadDir(work)
	if len(entries) == 0 {
		t.Fatal("empty work dir")
	}
	have := map[string]bool{}
	for _, en := range entries {
		have[en.Name()] = true
	}
	for _, r := range res {
		want := r.Kind != "segment" || r.End >= last-keepBehind
		if have[r.Name] != want {
			t.Errorf("%s (%s, ends at %.0fs): on disk = %v, want %v", r.Name, r.Kind, r.End, have[r.Name], want)
		}
	}
	if got*10 > baseline {
		t.Errorf("mux took %v against the %v of the same nested scan: every progress line rescans every resource (%d lines × %d resources)", got, baseline, len(lines), len(res))
	}
}
