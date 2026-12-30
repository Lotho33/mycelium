package downloads

import (
	"context"
	"fmt"
	"testing"

	"mycelium/internal/managers"
)

// The scheduler walks the queue blob by blob and asks each blob's plugin for
// its download window. The window is a property of the plugin, not of the blob,
// and it cannot change while a tick runs, so one tick must read dl_quality_hourly
// once per plugin — not once per queued blob. dispatchAudio walks the whole
// audio queue with no LIMIT and visits all of it when nothing can start: at
// 12:00 the learned window 01:00-07:00 is closed, so every blob of the season is
// rescheduled and the queue is walked to the end, every 15 s and at every wake().
// Options() had the same duplication inside one call: usualMaxHeight and
// preferredWindow each read the very same rows of the very same plugin.

// queueWindowed queues n blobs of one plugin asking for the preferred window.
func queueWindowed(t *testing.T, m *Manager, n int, raw bool) {
	t.Helper()
	for i := 1; i <= n; i++ {
		_, err := managers.DB.Exec(`INSERT INTO dl_blobs(blob_id, dedupe_key, plugin_id, stream_id, owner_id, status, use_window, created_at, raw)
			VALUES(?,?,?,?,?,?,1,?,?)`,
			fmt.Sprintf("b%d", i), fmt.Sprintf("k%d", i), "example", fmt.Sprintf("s%d", i), "p",
			StatusQueued, m.now().Unix(), raw)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// noStreaming lets the scheduler past its "someone is watching" check.
func noStreaming(t *testing.T) {
	t.Helper()
	prevAny, prevVideo := streamingActive, videoStreamingActive
	streamingActive = func() bool { return false }
	videoStreamingActive = func() bool { return false }
	t.Cleanup(func() { streamingActive, videoStreamingActive = prevAny, prevVideo })
}

func tickAudio(t *testing.T, n int) int {
	t.Helper()
	m, log := learnedEnv(t)
	noStreaming(t)
	queueWindowed(t, m, n, true)
	m.dispatchAudio(context.Background())
	return log.count("read")
}

func tickVideo(t *testing.T, n int) int {
	t.Helper()
	m, log := learnedEnv(t)
	noStreaming(t)
	queueWindowed(t, m, n, false)
	m.dispatch(context.Background())
	return log.count("read")
}

// A tick over a season of audio files reads the learned window once, however
// long the queue is: 40 episodes cost the same as 5.
func TestScheduler_DispatchAudioReadsLearnedWindowOncePerTick(t *testing.T) {
	small, large := tickAudio(t, 5), tickAudio(t, 40)
	if large > 1 {
		t.Fatalf("one dispatchAudio tick over 40 queued blobs read dl_quality_hourly %d times (a 5-blob tick read it %d): the learned window is looked up per blob instead of once per tick", large, small)
	}
}

// The video lane's tick does the same over its page of due blobs.
func TestScheduler_DispatchReadsLearnedWindowOncePerTick(t *testing.T) {
	small, large := tickVideo(t, 5), tickVideo(t, 40)
	if large > 1 {
		t.Fatalf("one dispatch tick over 40 queued blobs read dl_quality_hourly %d times (a 5-blob tick read it %d): the learned window is looked up per blob instead of once per tick", large, small)
	}
}

// One Options() needs the learned quality once: the usual height and the
// suggested window are the same rows of the same plugin at the same instant.
func TestOptions_ReadsLearnedQualityOnce(t *testing.T) {
	m, log := learnedEnv(t)
	o, err := m.Options(context.Background(), "example", "s1", "p")
	if err != nil {
		t.Fatal(err)
	}
	if !o.Available || o.PreferredHours != "01:00-07:00" || o.PreferredHoursSource != "learned" {
		t.Fatalf("options %+v: want the learned window", o)
	}
	if n := log.count("read"); n != 1 {
		t.Fatalf("Options read dl_quality_hourly %d times, want 1: the usual height and the window are two reads of the same rows", n)
	}
}
