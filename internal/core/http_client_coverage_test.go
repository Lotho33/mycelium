package core

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// --- parseBoolish / ParseBoolish -----------------------------------------

func TestParseBoolish(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{" yes ", true},
		{"On", true},
		{"0", false},
		{"false", false},
		{"no", false},
		{"", false},
		{"garbage", false},
	}
	for _, c := range cases {
		if got := parseBoolish(c.in); got != c.want {
			t.Errorf("parseBoolish(%q) = %v, want %v", c.in, got, c.want)
		}
		if got := ParseBoolish(c.in); got != c.want {
			t.Errorf("ParseBoolish(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// --- egress IPv6 preference -----------------------------------------------

func TestEgressPreferIPv6_SetGet(t *testing.T) {
	orig := EgressPreferIPv6()
	t.Cleanup(func() { SetEgressPreferIPv6(orig) })

	SetEgressPreferIPv6(true)
	if !EgressPreferIPv6() || !egressPreferIPv6() {
		t.Errorf("after SetEgressPreferIPv6(true): EgressPreferIPv6()=%v egressPreferIPv6()=%v, want true",
			EgressPreferIPv6(), egressPreferIPv6())
	}

	SetEgressPreferIPv6(false)
	if EgressPreferIPv6() || egressPreferIPv6() {
		t.Errorf("after SetEgressPreferIPv6(false): EgressPreferIPv6()=%v, want false", EgressPreferIPv6())
	}
}

// --- lookupHostCFFamily (no external DNS) ---------------------------------

func TestLookupHostCFFamily_LiteralIP(t *testing.T) {
	for _, v6 := range []bool{false, true} {
		got, err := lookupHostCFFamily(context.Background(), "203.0.113.7", v6)
		if err != nil {
			t.Fatalf("literal IP lookup (v6=%v): %v", v6, err)
		}
		if got != "203.0.113.7" {
			t.Errorf("literal IP lookup (v6=%v) = %q, want %q", v6, got, "203.0.113.7")
		}
	}
}

func TestLookupHostCFFamily_CacheHit(t *testing.T) {
	const host = "cf-cache-hit-test"
	key := host + "|4"
	dnsCache.Store(key, dnsCacheEntry{ip: "192.0.2.42", expires: time.Now().Add(time.Minute)})
	defer dnsCache.Delete(key)

	got, err := lookupHostCFFamily(context.Background(), host, false)
	if err != nil {
		t.Fatalf("cache hit: %v", err)
	}
	if got != "192.0.2.42" {
		t.Errorf("cache hit = %q, want 192.0.2.42", got)
	}
}

// An expired cache entry must be dropped and, with the resolvers pointed at
// a closed local UDP port, the lookup must fail without touching the network.
func TestLookupHostCFFamily_ExpiredEntryAndServersFail(t *testing.T) {
	const host = "cf-expired-test"
	key := host + "|4"
	dnsCache.Store(key, dnsCacheEntry{ip: "192.0.2.1", expires: time.Now().Add(-time.Second)})
	defer dnsCache.Delete(key)

	orig := dnsServers
	dnsServers = []string{"127.0.0.1:9"} // discard port, nothing listens
	defer func() { dnsServers = orig }()

	if _, err := lookupHostCFFamily(context.Background(), host, false); err == nil {
		t.Fatal("expected error when all resolvers fail, got nil")
	}
	// Expired entry must have been evicted.
	if _, ok := dnsCache.Load(key); ok {
		t.Error("expired cache entry was not deleted")
	}
}

// --- CFDialContext ----------------------------------------------------------

func TestCFDialContext_LiteralIP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	conn, err := CFDialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("CFDialContext to literal IP: %v", err)
	}
	defer conn.Close()
	if conn.RemoteAddr().String() != srv.Listener.Addr().String() {
		t.Errorf("remote addr = %s, want %s", conn.RemoteAddr(), srv.Listener.Addr())
	}
}

func TestCFDialContext_BadAddr(t *testing.T) {
	if _, err := CFDialContext(context.Background(), "tcp", "127.0.0.1"); err == nil {
		t.Fatal("expected error for addr without port")
	}
}

// Hostname resolved through a pre-seeded cache entry (no external DNS).
func TestCFDialContext_CachedHostname(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	const host = "cf-dial-cache-test"
	key := host + "|4"
	dnsCache.Store(key, dnsCacheEntry{ip: "127.0.0.1", expires: time.Now().Add(time.Minute)})
	defer dnsCache.Delete(key)

	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	conn, err := CFDialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Fatalf("CFDialContext via cached hostname: %v", err)
	}
	conn.Close()
}

// --- dockerAwareDialContext / httpDialContext ------------------------------

func TestDockerAwareDialContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	conn, err := dockerAwareDialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dockerAwareDialContext: %v", err)
	}
	conn.Close()

	if _, err := dockerAwareDialContext(context.Background(), "tcp", "not-an-address"); err == nil {
		t.Fatal("expected error for addr without port")
	}
}

func TestHTTPDialContext_IPSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	conn, err := httpDialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("httpDialContext: %v", err)
	}
	conn.Close()
}

func TestHTTPDialContext_NoDockerFallback(t *testing.T) {
	t.Setenv("MYCELIUM_DOCKER", "0")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := httpDialContext(ctx, "tcp", "127.0.0.1:9"); err == nil {
		t.Fatal("expected error with cancelled context")
	}
}

// With MYCELIUM_DOCKER=1 the container-DNS fallback is attempted; a
// cancelled context makes both attempts fail fast, so the original error
// is returned without any DNS or network dependency.
func TestHTTPDialContext_DockerFallbackAttempted(t *testing.T) {
	t.Setenv("MYCELIUM_DOCKER", "1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := httpDialContext(ctx, "tcp", "127.0.0.1:9")
	if err == nil {
		t.Fatal("expected error with cancelled context")
	}
}

// --- SetupHTTPClient: construction, options, timeout -----------------------

func TestSetupHTTPClient_Construction(t *testing.T) {
	SetupHTTPClient()
	if HTTPClient == nil {
		t.Fatal("HTTPClient is nil after SetupHTTPClient")
	}
	first := HTTPClient

	// sync.Once: a second call must not rebuild the client.
	SetupHTTPClient()
	if HTTPClient != first {
		t.Error("SetupHTTPClient rebuilt the client on second call (Once not respected)")
	}

	if HTTPClient.Timeout != 20*time.Second {
		t.Errorf("client Timeout = %v, want 20s", HTTPClient.Timeout)
	}
	tr, ok := HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport is %T, want *http.Transport", HTTPClient.Transport)
	}
	if tr.MaxIdleConns != 100 {
		t.Errorf("MaxIdleConns = %d, want 100", tr.MaxIdleConns)
	}
	if tr.MaxConnsPerHost != 100 {
		t.Errorf("MaxConnsPerHost = %d, want 100", tr.MaxConnsPerHost)
	}
	if tr.MaxIdleConnsPerHost != 100 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 100", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.DialContext == nil {
		t.Error("Transport.DialContext is nil")
	}
}

// --- shared client behaviour over httptest (loopback only) -----------------

func TestHTTPClient_RequestAndHeaders(t *testing.T) {
	SetupHTTPClient()

	headers := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.Header().Set("X-Echo", "yes")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("X-Test", "mycelium")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		t.Fatalf("HTTPClient.Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if got := resp.Header.Get("X-Echo"); got != "yes" {
		t.Errorf("response X-Echo = %q, want %q", got, "yes")
	}
	select {
	case got := <-headers:
		if got.Get("X-Test") != "mycelium" {
			t.Errorf("server saw X-Test = %q, want %q", got.Get("X-Test"), "mycelium")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server handler never ran")
	}
}

// Deadline propagation: the shared client honours a request context deadline
// instead of hanging until the 20s client timeout.
func TestHTTPClient_ContextDeadline(t *testing.T) {
	SetupHTTPClient()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	if _, err := HTTPClient.Do(req); err == nil {
		t.Fatal("expected deadline error, got nil")
	}
}

// --- parseDNSResponse extra branches ---------------------------------------

func TestParseDNSResponse_Errors(t *testing.T) {
	// Too short.
	if _, err := parseDNSResponse([]byte{0x00}, 0); err == nil {
		t.Error("expected error for short response")
	}

	// ID mismatch.
	msg := []byte{
		0x99, 0x99, // id != expected
		0x81, 0x80, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
	}
	if _, err := parseDNSResponse(msg, 0x1234); err == nil {
		t.Error("expected ID mismatch error")
	}

	// NXDOMAIN rcode.
	msg[3] = 0x83 // RCODE=3
	if _, err := parseDNSResponse(msg, 0x9999); err == nil {
		t.Error("expected RCODE error")
	}

	// No answers.
	msg = []byte{
		0x12, 0x34, 0x81, 0x80,
		0x00, 0x00, // QDCOUNT=0
		0x00, 0x00, // ANCOUNT=0
		0x00, 0x00, 0x00, 0x00,
	}
	if _, err := parseDNSResponse(msg, 0x1234); err == nil {
		t.Error("expected no-answers error")
	}
}

func TestParseDNSResponse_ARecord(t *testing.T) {
	want := "198.51.100.7"
	msg := []byte{
		0xab, 0xcd, // id
		0x81, 0x80, // flags
		0x00, 0x01, // QDCOUNT=1
		0x00, 0x01, // ANCOUNT=1
		0x00, 0x00, 0x00, 0x00,
		// question: 7"example" 3"com" 0, QTYPE=A QCLASS=IN
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0x03, 'c', 'o', 'm', 0x00,
		0x00, 0x01, 0x00, 0x01,
		// answer: name pointer, TYPE=A, CLASS=IN, TTL, RDLENGTH=4, rdata
		0xc0, 0x0c,
		0x00, 0x01, 0x00, 0x01,
		0x00, 0x00, 0x00, 0x3c,
		0x00, 0x04,
		198, 51, 100, 7,
	}
	got, err := parseDNSResponse(msg, 0xabcd)
	if err != nil {
		t.Fatalf("parseDNSResponse A record: %v", err)
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
