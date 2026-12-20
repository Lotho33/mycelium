//go:build !noremote

package remote

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/client/local"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A watch that ends while ctx is alive (the LocalAPI closes the stream, a
// decode error) must not be re-subscribed at once: against a LocalAPI that
// answers watch-ipn-bus with a body that ends immediately, the loop used to
// re-subscribe at full speed, burning CPU and hammering the LocalAPI.
func TestWatchIPNBusReconnectBacksOff(t *testing.T) {
	var subs atomic.Int64
	lc := &local.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/localapi/v0/watch-ipn-bus") {
			subs.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")), // ends at once: Next() -> io.EOF
			}, nil
		}
		return &http.Response{ // anything else (the status refresh): empty but valid
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("{}")),
		}, nil
	})}

	m := New(Config{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.watch(ctx, lc)
		close(done)
	}()

	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop after the context ended")
	}

	n := subs.Load()
	if n < 1 {
		t.Fatal("the IPN bus was never subscribed")
	}
	if n > 100 {
		t.Fatalf("the IPN bus was re-subscribed %d times in 150 ms: a watcher that ends while ctx is alive is reconnected with no backoff", n)
	}
}
