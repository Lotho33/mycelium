package api

import (
	"image/color"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// Regression (audit): prewarmOne used to register its imgInflight flight
// before waiting for a conversion slot. A client asking for the same image
// during that wait found a flight that holds no bytes yet and parked on
// <-f.done, a branch with no imgQueueWait bound and no fail-open redirect
// (image_proxy.go): it used none of the slots that were free, never got the
// 503 "busy", and answered 502 once the prewarm gave up after
// imgPrewarmMaxWait without ever fetching the image for it. The flight is now
// registered only once the prewarm holds a slot, so a waiting prewarm stays
// invisible to clients.
func TestPrewarmSlotWaitDoesNotParkClients(t *testing.T) {
	withPlainImgClient(t)
	red := solidPNG(t, color.NRGBA{200, 40, 200, 255}, 32, 32)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(red) //nolint:errcheck
	}))
	defer srv.Close()

	u := srv.URL + "/slot-wait.png?" + strconv.FormatInt(time.Now().UnixNano(), 36)
	cacheFile := imgCacheFile(u)

	// Every conversion slot is taken (a versus, or another /img): the prewarm
	// can only wait, and the client that arrives must keep its own bound.
	taken := cap(imgConvSem)
	for i := 0; i < taken; i++ {
		imgConvSem <- struct{}{}
	}
	freed := false
	release := func() {
		if freed {
			return
		}
		freed = true
		for i := 0; i < taken; i++ {
			<-imgConvSem
		}
	}
	defer release()

	prewarmDone := make(chan bool, 1)
	go func() { prewarmDone <- prewarmOne(u) }()
	time.Sleep(300 * time.Millisecond)

	imgInflightMu.Lock()
	waiting := imgInflight[cacheFile]
	imgInflightMu.Unlock()
	if waiting != nil {
		t.Error("prewarm is in its slot wait but already has an imgInflight flight: clients park on it unbounded and get a 502 when the prewarm gives up")
	}

	// The client takes its own path: it registers a flight of its own and waits
	// imgQueueWait for a slot, instead of parking on the prewarm.
	clientDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		ImageProxy(rec, imgReq(u))
		clientDone <- rec
	}()
	own := false
	deadline := time.Now().Add(2 * time.Second)
	for !own && time.Now().Before(deadline) {
		imgInflightMu.Lock()
		cur := imgInflight[cacheFile]
		imgInflightMu.Unlock()
		if cur != nil && cur != waiting {
			own = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !own {
		release()
		t.Fatal("client never registered its own flight: it is parked on the prewarm's flight, with no bound and no fail-open")
	}

	release()
	select {
	case rec := <-clientDone:
		if rec.Code != http.StatusOK {
			t.Errorf("client: status %d, want 200", rec.Code)
		}
	case <-time.After(imgQueueWait + 5*time.Second):
		release()
		t.Error("client still unanswered a whole imgQueueWait after a slot was free")
	}
	select {
	case <-prewarmDone:
	case <-time.After(imgPrewarmSlotWait + 5*time.Second):
		t.Error("prewarm never finished")
	}
	if hits.Load() == 0 {
		t.Error("upstream was never fetched")
	}
}
