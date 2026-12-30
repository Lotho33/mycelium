package logometa

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// waitUntil polls cond for up to 3 seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal(what)
}

func setFetch(t *testing.T, fn func(context.Context, string) (image.Image, error)) {
	t.Helper()
	Forget()
	setHook(t, &fetch, fn)
	setHook(t, &fetchBackdrop, fn)
	t.Cleanup(Forget)
}

func putOld(u string) {
	mu.Lock()
	entries[u] = &entry{Meta: Meta{W: 10, H: 5, Mid: 0.5, Halo: "light"}, At: now().Unix() - 60}
	mu.Unlock()
}

// Entries saved before the contour existed are still served, and measured
// again once.
func TestOldEntryIsServedAndMeasuredAgain(t *testing.T) {
	const u = "https://example.com/old.png"
	img := canvas()
	paint(img, 10, 10, 290, 80, inkWhite)
	setFetch(t, func(context.Context, string) (image.Image, error) { return img, nil })
	putOld(u)
	if m, ok := Lookup(u); !ok || m.W != 10 || m.Edges != nil {
		t.Fatalf("old entry = %+v %v, want it as it was", m, ok)
	}
	waitUntil(t, "never measured again", func() bool { m, _ := Lookup(u); return m.Edges != nil && m.W == 300 })
}

// When the second attempt fails the old numbers stay, and it is not repeated
// at every response.
func TestOldEntrySurvivesAFailedMeasurement(t *testing.T) {
	const u = "https://example.com/gone.png"
	calls := make(chan struct{}, 100)
	setFetch(t, func(context.Context, string) (image.Image, error) {
		calls <- struct{}{}
		return nil, errors.New("upstream 404")
	})
	putOld(u)
	Lookup(u)
	waitUntil(t, "not tried", func() bool {
		mu.RLock()
		defer mu.RUnlock()
		return entries[u].Retry != 0
	})
	for i := 0; i < 5; i++ {
		if m, ok := Lookup(u); !ok || m.W != 10 {
			t.Fatalf("after the failure: %+v %v", m, ok)
		}
	}
	time.Sleep(slowPause + 50*time.Millisecond)
	if len(calls) != 1 {
		t.Errorf("%d attempts, want 1", len(calls))
	}
}

func TestLookupBackdrop(t *testing.T) {
	const u = "https://example.com/fanart.jpg"
	pic := image.NewNRGBA(image.Rect(0, 0, 320, 180))
	paint(pic, 0, 0, 320, 180, inkWhite)
	var got string
	setFetch(t, func(_ context.Context, src string) (image.Image, error) { got = src; return pic, nil })
	if _, ok := LookupBackdrop(u); ok {
		t.Fatal("measured before it was asked for")
	}
	waitUntil(t, "never measured", func() bool { b, ok := LookupBackdrop(u); return ok && b.Mean[0] > 0.99 })
	if got != u {
		t.Errorf("fetched %q", got)
	}
	// The same address as a logo is another entry.
	mu.RLock()
	defer mu.RUnlock()
	if entries[u] != nil {
		t.Error("the picture was recorded as a logo")
	}
}

func TestOnHold(t *testing.T) {
	for _, c := range []struct{ busy, low, fresh, old bool }{
		{false, false, false, false}, {false, true, false, false},
		{true, false, false, true}, {true, true, true, true},
	} {
		if fresh, old := onHold(c.busy, c.low); fresh != c.fresh || old != c.old {
			t.Errorf("busy %v, low-end %v: hold new %v, old %v", c.busy, c.low, fresh, old)
		}
	}
}

func TestLowEndNeverQueuesABackdrop(t *testing.T) {
	const fan = "https://example.com/low-end.jpg"
	setFetch(t, func(context.Context, string) (image.Image, error) { return nil, errors.New("no") })
	setHook(t, &lowEnd, func() bool { return true })
	LookupBackdrop(fan)
	mu.RLock()
	defer mu.RUnlock()
	if pending[backdropKey+fan] || entries[backdropKey+fan] != nil {
		t.Error("a low-end machine measured a background")
	}
}

func TestBackdropLimits(t *testing.T) {
	pic := func(w, h int) []byte {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	files := map[string][]byte{"/ok": pic(1280, 720), "/original": pic(3840, 2160), "/heavy": append(pic(1280, 720), make([]byte, maxBackdropBytes)...)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(files[r.URL.Path]) }))
	defer srv.Close()
	setHook(t, &client, srv.Client()) // the real one refuses loopback addresses
	for path, want := range map[string]bool{"/ok": true, "/original": false, "/heavy": false} {
		if _, err := fetchBackdropImage(context.Background(), srv.URL+path); (err == nil) != want {
			t.Errorf("%s: err = %v", path, err)
		}
	}
}
