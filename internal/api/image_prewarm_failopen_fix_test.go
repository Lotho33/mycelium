package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// Regression (audit): /img fails open — when the upstream image does not come
// back the handler answers 302 to the original URL so the player loads it from
// the source. A client that joined the imgInflight flight of a *failing*
// prewarm instead got 502 "image unavailable", with no redirect and no bound of
// its own (imgQueueWait only guards whoever acquires imgConvSem). The joiner
// now redirects like the leader.
func TestPrewarmFailureKeepsClientFailOpen(t *testing.T) {
	withPlainImgClient(t)

	// The prewarm registers its flight only once it holds a conversion slot:
	// take back anything a previous test may have left.
drain:
	for {
		select {
		case <-imgConvSem:
		default:
			break drain
		}
	}

	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)

	// (a) The leader's own contract: same failing fetch, redirect to the source.
	leaderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer leaderSrv.Close()
	leaderURL := leaderSrv.URL + "/leader-" + nonce + ".png"

	rec := httptest.NewRecorder()
	ImageProxy(rec, imgReq(leaderURL))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != leaderURL {
		t.Fatalf("leader with a failed fetch: status %d Location %q, want 302 to %s", rec.Code, rec.Header().Get("Location"), leaderURL)
	}

	// (b) The prewarm is already converting the same image and then fails.
	gate := make(chan struct{})
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		w.WriteHeader(http.StatusNotFound)
	}))
	defer stallSrv.Close()
	prewarmURL := stallSrv.URL + "/prewarm-" + nonce + ".png"
	cacheFile := imgCacheFile(prewarmURL)

	prewarmDone := make(chan bool, 1)
	go func() { prewarmDone <- prewarmOne(prewarmURL) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		imgInflightMu.Lock()
		flight := imgInflight[cacheFile]
		imgInflightMu.Unlock()
		if flight != nil {
			break
		}
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("the prewarm never registered its flight: it cannot park a client")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The client arrives while the flight is in the table, so it joins it and
	// waits on <-f.done instead of fetching.
	clientDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		clientRec := httptest.NewRecorder()
		ImageProxy(clientRec, imgReq(prewarmURL))
		clientDone <- clientRec
	}()
	time.Sleep(100 * time.Millisecond)

	close(gate) // the prewarm's fetch now answers 404
	select {
	case done := <-prewarmDone:
		if done {
			t.Error("prewarm reported success for a 404 upstream")
		}
	case <-time.After(imgPrewarmTimeout + 5*time.Second):
		t.Fatal("the prewarm never finished")
	}

	select {
	case clientRec := <-clientDone:
		if clientRec.Code != http.StatusFound || clientRec.Header().Get("Location") != prewarmURL {
			t.Errorf("client joining the failing prewarm: status %d Location %q, want 302 to %s (the fail-open of /img)",
				clientRec.Code, clientRec.Header().Get("Location"), prewarmURL)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client joined the flight and was never answered")
	}
}
