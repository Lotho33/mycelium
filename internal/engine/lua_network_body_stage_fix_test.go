package engine

import (
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fixedBodyRT answers every request with the same body without a real server:
// the region measured below is a few KB per request, and an httptest server
// runs in the same process, so its own bookkeeping would be counted too.
type fixedBodyRT struct{ body string }

func (rt fixedBodyRT) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{},
		ContentLength: int64(len(rt.body)),
		Body:          io.NopCloser(strings.NewReader(rt.body)),
		Request:       &http.Request{Header: http.Header{}},
	}, nil
}

// Reading the body with io.Copy makes io allocate its own staging buffer, sized
// on the io.LimitReader cap (32 MiB for network.fetch/get/post, 8 MiB for
// get_many) because the LimitReader hides the body's WriterTo and
// strings.Builder has no ReadFrom. That is a fixed ~32 KB of garbage per
// response, whatever the body is: plugins fetch 1-2 KB of JSON, and
// network.get_many holds up to maxGetManyRequests of them at once.
func TestDoSDKHTTP_SmallBodyPaysNoStagingBuffer(t *testing.T) {
	const want = `{"ok":true}`
	opts := SDKOpts{PluginID: "stage", HTTPClient: &http.Client{Transport: fixedBodyRT{body: want}}}
	scope := &callScope{}
	req := sdkRequest{method: http.MethodGet, url: "http://plugin.test/x", timeout: 5 * time.Second}

	for range 5 {
		if r := opts.doSDKHTTP(scope, req, maxSDKResponseBytes); r.err != "" {
			t.Fatalf("doSDKHTTP: %s", r.err)
		}
	}

	const iters = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range iters {
		r := opts.doSDKHTTP(scope, req, maxSDKResponseBytes)
		if r.err != "" {
			t.Fatalf("doSDKHTTP: %s", r.err)
		}
		if r.body != want {
			t.Fatalf("body = %q, want %q", r.body, want)
		}
	}
	runtime.ReadMemStats(&after)

	perReq := float64(after.TotalAlloc-before.TotalAlloc) / iters
	t.Logf("allocated %.1f KiB per request of a %d-byte body", perReq/1024, len(want))
	// A tiny reply costs one client.Do plus the body; the only way past this
	// bound is a staging buffer sized on the response, not on maxBody.
	if perReq > 12<<10 {
		t.Errorf("doSDKHTTP allocated %.1f KiB to read a %d-byte body: the body is staged through a buffer sized on maxBody (%d bytes)",
			perReq/1024, len(want), maxSDKResponseBytes)
	}
}

// The cap must still hold after the staging change: one byte over maxBody is an
// error, not a truncated body.
func TestDoSDKHTTP_StillRejectsBodyOverMax(t *testing.T) {
	opts := SDKOpts{PluginID: "stage", HTTPClient: &http.Client{Transport: fixedBodyRT{body: strings.Repeat("x", 100)}}}
	scope := &callScope{}
	req := sdkRequest{method: http.MethodGet, url: "http://plugin.test/x", timeout: 5 * time.Second}

	r := opts.doSDKHTTP(scope, req, 64)
	if r.err == "" {
		t.Fatalf("a 100-byte body was accepted under a 64-byte cap (status %d, %d bytes)", r.status, len(r.body))
	}
	if r.status != http.StatusOK {
		t.Errorf("status = %d, want 200 with an error set", r.status)
	}
}
