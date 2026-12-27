package engine

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// A plugin response body must be allocated once, not once per doubling of an
// unsized bytes.Buffer plus the whole-body copy that bytes.Buffer.String()
// makes. mycelium.network.* reads up to maxSDKResponseBytes (32 MiB) per
// request and get_many holds maxGetManyRequests of them at once, so the extra
// copies are the difference between a few MiB and tens of MiB per fetch.
//
// The measured region is one doSDKHTTP over a connection that is already warm,
// so what it counts is the body copy, not the dial.
func TestDoSDKHTTP_BodyAllocatedOnce(t *testing.T) {
	const bodySize = 4 << 20 // 4 MiB: a realistic plugin payload
	body := make([]byte, bodySize)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The Content-Length header is what makes resp.ContentLength known, and
		// therefore what lets the body be sized in a single allocation.
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	opts := SDKOpts{PluginID: "body-alloc", HTTPClient: http.DefaultClient}
	scope := &callScope{}
	req := sdkRequest{method: http.MethodGet, url: srv.URL + "/big", timeout: 30 * time.Second}

	want := string(body)
	out := opts.doSDKHTTP(scope, req, maxSDKResponseBytes)
	if out.err != "" {
		t.Fatalf("doSDKHTTP: %s", out.err)
	}
	if out.status != http.StatusOK || len(out.body) != bodySize {
		t.Fatalf("status=%d len(body)=%d, want 200 and %d", out.status, len(out.body), bodySize)
	}
	if out.body != want {
		t.Fatal("the body the plugin got is not what the server sent")
	}

	// Warm up: connection, TLS-free transport buffers and the retry path are
	// not what this test is about.
	for range 3 {
		opts.doSDKHTTP(scope, req, maxSDKResponseBytes)
	}

	const iters = 5
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range iters {
		if r := opts.doSDKHTTP(scope, req, maxSDKResponseBytes); r.err != "" {
			t.Fatalf("doSDKHTTP: %s", r.err)
		}
	}
	runtime.ReadMemStats(&after)

	perReq := float64(after.TotalAlloc-before.TotalAlloc) / iters
	t.Logf("allocated %.2f MiB per request of %d MiB (%.2fx the body)",
		perReq/(1<<20), bodySize>>20, perReq/float64(bodySize))
	// A single pre-sized body plus the transport's own bookkeeping stays under
	// 2x; the doubling buffer alone already exceeds it.
	if perReq > 2*bodySize {
		t.Errorf("doSDKHTTP allocated %.2f MiB (%.2fx) to read a %d MiB body: the body is being copied more than once",
			perReq/(1<<20), perReq/float64(bodySize), bodySize>>20)
	}
}
