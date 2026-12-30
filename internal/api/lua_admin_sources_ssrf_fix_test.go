package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The URL check on a source is not enough on its own: CheckURLNotSSRF resolves
// through net.DefaultResolver and guardDNSCache, and it returns nil when that
// lookup fails, while the transport dials again through a different resolver
// stack (CFDialContext, its own dnsCache, plus the Docker fallback). The address
// dialed is therefore never the one that was checked, and a source that answers
// with an internal address the second time (DNS rebinding at TTL 0, or a check
// that failed open) reaches loopback or the cloud metadata service. Only the
// dialer can pin the address it connects to, so the download client must own an
// SSRF-guarded one.
func TestAuditSourceHTTPClient_UnguardedTransportAllowsSSRF(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal"))
	}))
	t.Cleanup(srv.Close)

	// The check let the URL through, whatever the reason: from here on only the
	// dialer can stop the download.
	orig := checkSourceURL
	checkSourceURL = func(context.Context, string) error { return nil }
	t.Cleanup(func() { checkSourceURL = orig })

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/latest/meta-data", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := sourceHTTPClient().Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("the download client dialed %s (%d request(s) served): its transport has no SSRF guard", srv.URL, hits.Load())
	}
	if !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("download error = %v; want the dialer to refuse the internal address", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("the internal server was reached %d time(s)", got)
	}
}
