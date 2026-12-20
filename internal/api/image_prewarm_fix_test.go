package api

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// Regression (audit #1): a catalog poster_url can be accepted by
// prewarmable() (prefix/suffix only) yet rejected by url.Parse. prewarmOne
// used to discard http.NewRequestWithContext's error and hand the nil
// *http.Request to imgFetchEncode, which panicked on r.Context().
func TestPrewarmOne_MalformedURLNoPanic(t *testing.T) {
	bad := "http://127.0.0.1:1/%zz"
	if !prewarmable(bad) {
		t.Fatalf("premise: prewarmable(%q) = false", bad)
	}
	if _, err := http.NewRequestWithContext(context.Background(), http.MethodGet, bad, nil); err == nil {
		t.Fatalf("premise: http.NewRequestWithContext accepted %q", bad)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("prewarmOne(%q) panicked: %v", bad, r)
		}
	}()
	if prewarmOne(bad) {
		t.Errorf("prewarmOne(%q) = true, want false", bad)
	}
}

// Regression (audit #2): the recover used to sit in prewarmWorker's
// goroutine scope, so a single panic inside prewarmOne killed the only
// worker for good (imgPrewarmOnce had already fired: nothing could restart
// it) and skipped delete(imgPrewarmQueued, u). The recover is now per item,
// so the worker survives and the queued entry is always removed.
func TestPrewarmWorker_SurvivesItemPanic(t *testing.T) {
	waitQueueDrained(t)

	origSem := imgConvSem
	t.Cleanup(func() { imgConvSem = origSem }) // a failure midway must not leave it closed
	imgPrewarmMu.Lock()
	imgPrewarmOnce = sync.Once{}
	imgPrewarmCh = make(chan string, imgPrewarmQueue)
	imgPrewarmQueued = map[string]bool{}
	imgPrewarmMu.Unlock()

	// A closed conversion slot makes prewarmOne panic ("send on closed
	// channel"): a panic source that survives the malformed-URL fix.
	closed := make(chan struct{})
	close(closed)
	imgConvSem = closed

	bad := "http://127.0.0.1:1/bad.png"
	queuePrewarm(bad)
	waitQueuedGone(t, bad)

	// The worker is still alive: give it the real slot back and check a
	// later URL is consumed too (its fetch fails fast, writes no cache).
	imgConvSem = origSem
	normal := "http://127.0.0.1:1/normal.png"
	queuePrewarm(normal)
	waitQueuedGone(t, normal)
}

func waitQueueDrained(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		imgPrewarmMu.Lock()
		drained := len(imgPrewarmCh) == 0 && len(imgPrewarmQueued) == 0
		imgPrewarmMu.Unlock()
		if drained {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("prewarm queue never drained; a previous test left the worker busy")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitQueuedGone(t *testing.T, u string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		imgPrewarmMu.Lock()
		gone := !imgPrewarmQueued[u]
		imgPrewarmMu.Unlock()
		if gone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was never dequeued: the prewarm worker died on it", u)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
