package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// relayProbe is a fake browser service counting the /v1/fetch calls it gets.
// ConnectBrowserClient also fires a background /health probe against it, so
// the counter is mutex-guarded and only fetches are counted.
type relayProbe struct {
	mu  sync.Mutex
	n   int
	srv *httptest.Server
}

func newRelayProbe(t *testing.T) *relayProbe {
	t.Helper()
	p := &relayProbe{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/fetch" {
			p.mu.Lock()
			p.n++
			p.mu.Unlock()
		}
		w.WriteHeader(200)
	}))
	t.Cleanup(p.srv.Close)
	useRelay(t, p.srv.URL, "")
	return p
}

func (p *relayProbe) fetches() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n
}

// When the relay is handed an egress proxy (proxyURL != ""), the browser
// service resolves and connects the target on the proxy's side, so the guard
// must be the same one the direct proxied path applies (core.CheckEgressURL
// with proxied=true → checkProxiedHost), not the resolving one: through a
// VPN egress a non-public address can only mean the proxy's own host or
// network. Before, the relay always used CheckURLNotSSRF, which lets
// RFC1918/ULA/CGNAT through unless MYCELIUM_PROXY_BLOCK_PRIVATE=1, so a
// proxied profile handed those targets to the browser service while the same
// URL on the direct proxied path was refused before reaching the proxy.
func TestRelayRoundTripper_UsesTheProxiedGuardWhenAProxyIsConfigured(t *testing.T) {
	probe := newRelayProbe(t)

	rt := &relayRoundTripper{proxyURL: "socks5://vpn:1080"}
	for _, target := range []string{
		"http://192.168.1.50/seg/1.ts",
		"http://10.0.0.7/seg/1.ts",
		"http://172.16.3.9/seg/1.ts",
		"http://100.64.0.1/seg/1.ts",
		"http://[fc00::1]/seg/1.ts",
	} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		if _, err := rt.RoundTrip(req); err == nil {
			t.Errorf("RoundTrip(%s) with an egress proxy succeeded, want refused", target)
		}
	}
	if n := probe.fetches(); n != 0 {
		t.Errorf("browser service received %d fetches for non-public targets, want 0", n)
	}
}

// The proxied guard must not over-block: a public target still goes through,
// with the proxy handed to the browser service.
func TestRelayRoundTripper_ProxiedGuardStillAllowsPublicTargets(t *testing.T) {
	probe := newRelayProbe(t)

	rt := &relayRoundTripper{proxyURL: "socks5://vpn:1080"}
	req, _ := http.NewRequest(http.MethodGet, "https://93.184.216.34/seg/1.ts", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	resp.Body.Close()
	if n := probe.fetches(); n != 1 {
		t.Errorf("browser service fetches = %d, want 1", n)
	}
}
