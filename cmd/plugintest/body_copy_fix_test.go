package main

import (
	"io"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Every request a plugin makes under test goes through fakeNet.RoundTrip, and
// the canned body is already an immutable string inside the route: wrapping it
// with bytes.NewReader([]byte(hit.body)) copies all of it, per request. A test
// file that mocks a ~50 KiB catalogue page and walks it (search, pagination,
// network.get_many, which fans out to many URLs at once) pays that memcpy on
// every one of its requests.
func allocBytesPerRoundTrip(f *fakeNet, iters int) float64 {
	req, err := http.NewRequest(http.MethodGet, "https://api.example.org/page", nil)
	if err != nil {
		panic(err)
	}
	var sink io.ReadCloser
	for i := 0; i < iters/4+1; i++ { // warm-up
		resp, err := f.RoundTrip(req)
		if err != nil {
			panic(err)
		}
		sink = resp.Body
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < iters; i++ {
		resp, err := f.RoundTrip(req)
		if err != nil {
			panic(err)
		}
		sink = resp.Body
	}
	runtime.ReadMemStats(&after)
	_ = sink
	return float64(after.TotalAlloc-before.TotalAlloc) / float64(iters)
}

func TestFakeNet_RoundTripDoesNotCopyTheCannedBody(t *testing.T) {
	const bigSize = 1 << 20 // 1 MiB, well past any per-request noise
	f := func(body string) *fakeNet {
		return &fakeNet{routes: []route{{re: regexp.MustCompile(".*"), status: 200, body: body}}}
	}
	small := allocBytesPerRoundTrip(f("abc"), 2000)
	bigBody := strings.Repeat("x", bigSize)
	big := allocBytesPerRoundTrip(f(bigBody), 1000)

	// Without the copy the two runs differ by a few bytes (the reader struct);
	// with []byte(hit.body) the difference is the body itself. A bound of 1/16
	// of the body leaves room for allocator and measurement noise.
	if extra := big - small; extra > bigSize/16 {
		t.Errorf("RoundTrip alloca %.0f B in piu' per un body da %d B: il body "+
			"viene copiato invece di essere referenziato (baseline %.0f B/req)",
			extra, bigSize, small)
	}
}

// strings.NewReader hands every response a reader over the same immutable
// string, so network.get_many (parallel requests, same route) must still get
// the whole body on each one.
func TestFakeNet_RoutesServeTheWholeBodyToConcurrentReaders(t *testing.T) {
	body := strings.Repeat("catalogo-", 8000)
	net := &fakeNet{routes: []route{{re: regexp.MustCompile(".*"), status: 200, body: body}}}
	client := &http.Client{Transport: net}

	const workers = 32
	var wg sync.WaitGroup
	got := make([]string, workers)
	errs := make([]error, workers)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := client.Get("https://api.example.org/page?page=" + strconv.Itoa(i))
			if err != nil {
				errs[i] = err
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			errs[i] = err
			got[i] = string(b)
		}(i)
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil {
			t.Fatalf("richiesta %d: %v", i, errs[i])
		}
		if got[i] != body {
			t.Fatalf("richiesta %d: body da %d byte, attesa %d byte", i, len(got[i]), len(body))
		}
	}
}
