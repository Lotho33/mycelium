package api

import (
	"bytes"
	"io"
	"testing"
	"time"
)

// Regression (audit #1): tsTailGuard appended every byte after the first bad
// packet to g.pend with no cap, so a corrupt upstream body (an error page
// spliced mid-stream, a truncated segment) made the producer keep the whole
// tail in memory: the bytes never reached segPipe, so the producer never hit
// its segmentBufferLimit backpressure and the player stalled while the RAM
// grew. Held bytes are now dropped past a cap and counted in trimmed.
func TestTSTailGuardHeldTailIsCapped(t *testing.T) {
	ts := fakeTS(40)
	junk := make([]byte, 40<<20) // no 0x47 anywhere: the sync never resumes
	const chunk = 32 << 10
	const heldCap = 1 << 20 // what the guard may hold: far under the junk, far over the cap

	var out bytes.Buffer
	g := &tsTailGuard{out: &out}
	maxHeld := 0
	push := func(b []byte) {
		g.Write(b)
		if len(g.pend) > maxHeld {
			maxHeld = len(g.pend)
		}
	}
	push(ts)
	for off := 0; off < len(junk); off += chunk {
		n := min(chunk, len(junk)-off)
		push(junk[off : off+n])
	}
	g.finish()

	if maxHeld > heldCap {
		t.Errorf("guard held %d bytes at once, want at most %d (junk tail is %d)", maxHeld, heldCap, len(junk))
	}
	if out.Len() != len(ts) {
		t.Errorf("guard passed %d bytes, want the %d TS bytes", out.Len(), len(ts))
	}
	if g.trimmed != len(junk) {
		t.Errorf("trimmed = %d, want the whole %d junk tail", g.trimmed, len(junk))
	}
}

// Regression (audit #1): Write ran tsSyncOffset over the whole held buffer at
// every write, so the longer the corrupt tail the more it cost: quadratic in
// its length. The scan now resumes where it stopped.
func TestTSTailGuardHeldTailIsNotRescanned(t *testing.T) {
	const size = 16 << 20
	const chunk = 16 << 10
	junk := make([]byte, size)
	g := &tsTailGuard{out: io.Discard}
	start := time.Now()
	for off := 0; off < size; off += chunk {
		g.Write(junk[off : off+chunk])
	}
	g.finish()
	// Rescanning the tail cost 3.0s for this workload before the fix.
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Errorf("holding %d MiB of junk took %s: the held tail is rescanned at every write", size>>20, el)
	}
}

// The scan resume must not miss a sync that only completes once enough bytes
// are held: a match starting before the resumed offset can still need the new
// bytes to be confirmed.
func TestTSTailGuardSyncResumesAfterRescanResume(t *testing.T) {
	ts := fakeTS(20)
	// One bad packet, then junk, then the stream resumes deep into the tail:
	// the first candidate sync sits inside the already-scanned prefix.
	body := append(append([]byte(nil), ts...), make([]byte, 188)...)
	body = append(body, make([]byte, 4096)...)
	resumed := append([]byte(nil), fakeTS(60)...)
	body = append(body, resumed...)

	var out bytes.Buffer
	g := &tsTailGuard{out: &out}
	for off := 0; off < len(body); off += 1000 {
		n := min(1000, len(body)-off)
		g.Write(body[off : off+n])
	}
	g.finish()
	if !g.free {
		t.Fatalf("guard stayed held: the sync after the junk was not found")
	}
	if !bytes.Equal(out.Bytes(), body) {
		t.Errorf("guard passed %d bytes, want all %d (trimTSTail keeps data after a corrupt packet)", out.Len(), len(body))
	}
}
