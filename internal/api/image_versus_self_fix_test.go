package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// A badge that is one of mycelium's own image URLs must never be fetched over
// HTTP from myself: serveVersus holds an imgConvSem slot for the whole
// conversion, so the inner request would wait for a second slot and answer
// "busy" after imgQueueWait — on a low-end box (imgConversions() == 1) a single
// unauthenticated request stalls every image of the dashboard. /img?u= already
// resolves such URLs in process (imgSelfTarget); the h/a of /img/versus had no
// equivalent, so they went out over the wire.
func TestImageVersus_SelfBadgeNeverFetchedOverHTTP(t *testing.T) {
	withPlainImgClient(t)
	badges := badgeServer(t)
	self, selfHits := selfHost(t)

	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	red, blue := badges.URL+"/red.png?"+nonce, badges.URL+"/blue.png?"+nonce
	tooDeep := self.URL + "/img?u=" + b64("https://example.com/p.png")
	for i := 0; i <= imgMaxSelfNesting; i++ {
		tooDeep = self.URL + "/img?u=" + b64(tooDeep)
	}

	for _, c := range []struct {
		name string
		h    string
		want int
	}{
		{"my /img of a badge", self.URL + "/img?u=" + b64(red), http.StatusOK},
		{"my /img/versus as a badge", self.URL + "/img/versus?h=" + b64(red) + "&a=" + b64(blue), http.StatusBadRequest},
		{"my /img nested too deep", tooDeep, http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		ImageVersus(rec, versusReq(c.h, blue))
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d: %s", c.name, rec.Code, c.want, rec.Body.String())
		}
		if rec.Code == http.StatusOK && rec.Header().Get("Content-Type") != "image/webp" {
			t.Errorf("%s: content type %q", c.name, rec.Header().Get("Content-Type"))
		}
	}
	if n := selfHits.Load(); n != 0 {
		t.Errorf("mycelium's own URL fetched over HTTP %d times", n)
	}
}

// Same request with every conversion slot but one taken: resolving the badge in
// process needs the slot the request already holds, while fetching my own /img
// over HTTP would need a second one and wait imgQueueWait. The self host serves
// the real handler, so the nested request really queues on imgConvSem. The
// request context is bounded well below imgQueueWait so a regression fails
// instead of hanging.
func TestImageVersus_SelfBadgeNeedsOnlyItsOwnSlot(t *testing.T) {
	withPlainImgClient(t)
	badges := badgeServer(t)
	var selfHits atomic.Int32
	self := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		selfHits.Add(1)
		ImageProxy(w, r)
	}))
	t.Cleanup(self.Close)

	for i := 0; i < cap(imgConvSem)-1; i++ {
		imgConvSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(imgConvSem)-1; i++ {
			<-imgConvSem
		}
	}()

	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	home := self.URL + "/img?u=" + b64(badges.URL+"/red.png?"+nonce)
	away := badges.URL + "/blue.png?" + nonce

	ctx, cancel := context.WithTimeout(context.Background(), imgQueueWait/5)
	defer cancel()
	rec := httptest.NewRecorder()
	ImageVersus(rec, versusReq(home, away).WithContext(ctx))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("status %d, type %q: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if n := selfHits.Load(); n != 0 {
		t.Fatalf("mycelium's own URL fetched over HTTP %d times", n)
	}
}
