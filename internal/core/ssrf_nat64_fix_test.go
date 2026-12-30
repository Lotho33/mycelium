package core

// Regression tests for NAT64: an RFC 6052 address *encodes* an IPv4 target in
// its last 32 bits (64:ff9b::7f00:0001 is 127.0.0.1), and 64:ff9b::/96 is a
// globally routable prefix, so none of net.IP's IsLoopback/IsPrivate/
// IsLinkLocalUnicast recognises it. BlockedProxyIP therefore let a loopback,
// LAN or cloud-metadata target through on every path that funnels into it —
// the literal-IP branch of GuardedDialContext, the resolved-address loop, and
// checkProxiedHost.

import (
	"context"
	"net"
	"testing"
)

// The always-blocked classes, spelled as NAT64 addresses.
func TestAuditBlockedProxyIP_NAT64EncodedTargets(t *testing.T) {
	cases := []struct {
		ip string
		v4 string
	}{
		{"64:ff9b::7f00:0001", "127.0.0.1"},         // loopback
		{"64:ff9b::a9fe:a9fe", "169.254.169.254"},   // cloud metadata
		{"64:ff9b:1::a9fe:a9fe", "169.254.169.254"}, // local-use prefix, same target
		{"64:ff9b::a00:0001", "10.0.0.1"},           // RFC1918
		{"64:ff9b::6464:0001", "100.64.0.1"},        // CGNAT
		{"64:ff9b::", "0.0.0.0"},                    // unspecified
		{"64:ff9b::e000:0001", "224.0.0.1"},         // multicast
	}
	orig := proxyBlockPrivate
	t.Cleanup(func() { proxyBlockPrivate = orig })

	proxyBlockPrivate = true
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("bad test IP %q", c.ip)
		}
		if !BlockedProxyIP(ip) {
			t.Errorf("BlockedProxyIP(%s) = false, want true (encodes %s)", c.ip, c.v4)
		}
	}

	// RFC1918/CGNAT keep following the flag, like their native spellings.
	proxyBlockPrivate = false
	for _, c := range cases[3:5] {
		if BlockedProxyIP(net.ParseIP(c.ip)) {
			t.Errorf("BlockedProxyIP(%s) = true with MYCELIUM_PROXY_BLOCK_PRIVATE off", c.ip)
		}
	}
	// The always-blocked classes must stay blocked regardless.
	for _, c := range cases[:3] {
		if !BlockedProxyIP(net.ParseIP(c.ip)) {
			t.Errorf("BlockedProxyIP(%s) = false, want true (encodes %s)", c.ip, c.v4)
		}
	}
	// A NAT64 address encoding a public IPv4 must still be reachable.
	for _, s := range []string{"64:ff9b::808:808", "64:ff9b::5db8:d822"} {
		if BlockedProxyIP(net.ParseIP(s)) {
			t.Errorf("BlockedProxyIP(%s) = true, want false (public IPv4)", s)
		}
	}
}

// checkProxiedHost must refuse the same targets before they reach the proxy.
func TestAuditCheckProxiedHost_NAT64Targets(t *testing.T) {
	for _, h := range []string{
		"64:ff9b::7f00:0001",
		"64:ff9b:1::a9fe:a9fe",
		"64:ff9b::a9fe:a9fe",
		"64:ff9b::a00:0001",
		"64:ff9b::c0a8:0001",
		"64:ff9b::",
	} {
		if err := checkProxiedHost(h); err == nil {
			t.Errorf("checkProxiedHost(%q) = nil, want refusal", h)
		}
	}
	for _, h := range []string{"64:ff9b::808:808", "64:ff9b::5db8:d822"} {
		if err := checkProxiedHost(h); err != nil {
			t.Errorf("checkProxiedHost(%q) = %v, want nil", h, err)
		}
	}
}

// The URL check on the proxied path (what the browser-service relay and the
// Lua SDK call) must refuse them too.
func TestAuditCheckEgressURLProxied_NAT64Targets(t *testing.T) {
	ctx := context.Background()
	// The proxied path refuses non-public targets, so RFC1918 is in the list.
	for _, rawURL := range []string{
		"http://[64:ff9b::7f00:0001]/",
		"http://[64:ff9b:1::a9fe:a9fe]/latest/meta-data/",
		"http://[64:ff9b::a00:0001]/",
	} {
		if err := CheckEgressURL(ctx, rawURL, true); err == nil {
			t.Errorf("CheckEgressURL(%q, proxied=true) = nil, want refusal", rawURL)
		}
	}
	// The direct path only refuses the always-blocked classes.
	for _, rawURL := range []string{
		"http://[64:ff9b::7f00:0001]/",
		"http://[64:ff9b:1::a9fe:a9fe]/latest/meta-data/",
	} {
		if err := CheckURLNotSSRF(ctx, rawURL); err == nil {
			t.Errorf("CheckURLNotSSRF(%q) = nil, want refusal", rawURL)
		}
	}
	// RFC1918 stays allowed directly, as its native spelling is.
	if err := CheckURLNotSSRF(ctx, "http://[64:ff9b::a00:0001]/"); err != nil {
		t.Errorf("CheckURLNotSSRF RFC1918 NAT64 = %v, want nil", err)
	}
	if err := CheckEgressURL(ctx, "https://[64:ff9b::808:808]/", true); err != nil {
		t.Errorf("CheckEgressURL public NAT64 = %v, want nil", err)
	}
}

// Both GuardedDialContext branches: the literal-IP one and the one over
// addresses a resolver answered. A stub base dialer is the proof: when the
// guard refuses it is never invoked, so no traffic can leave.
func TestAuditGuardedDialContext_NAT64Targets(t *testing.T) {
	for _, addr := range []string{
		"[64:ff9b::7f00:0001]:443",
		"[64:ff9b:1::a9fe:a9fe]:80",
		"[64:ff9b::]:443",
	} {
		called := false
		base := func(ctx context.Context, network, a string) (net.Conn, error) {
			called = true
			return nil, nil
		}
		if _, err := GuardedDialContext(base)(context.Background(), "tcp", addr); err == nil {
			t.Errorf("dial(%s) succeeded, want blocked", addr)
		}
		if called {
			t.Errorf("base dialer was called for %s: the traffic would leave", addr)
		}
	}
	// A public NAT64 target is still dialed.
	called := false
	base := func(ctx context.Context, network, a string) (net.Conn, error) {
		called = true
		return nil, nil
	}
	if _, err := GuardedDialContext(base)(context.Background(), "tcp", "[64:ff9b::808:808]:443"); err != nil {
		t.Errorf("dial of a public NAT64 literal errored: %v", err)
	}
	if !called {
		t.Error("base dialer was not called for a public NAT64 literal")
	}
}

// A resolver answering a NAT64-encoded loopback (DNS64-style, or an adversary's
// AAAA record) must not slip past the guard.
func TestAuditGuardedDialContext_NAT64FromResolver(t *testing.T) {
	fakeDNS(t,
		func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("64:ff9b::7f00:0001")}}, nil
		},
		func(context.Context, string) ([]net.IPAddr, error) { return nil, net.UnknownNetworkError("unused") },
	)
	called := false
	base := func(ctx context.Context, network, addr string) (net.Conn, error) {
		called = true
		return nil, nil
	}
	if _, err := GuardedDialContext(base)(context.Background(), "tcp", "nat64.example:443"); err == nil {
		t.Error("dial of a NAT64-encoded loopback succeeded, want blocked")
	}
	if called {
		t.Error("base dialer was called after a resolver answered a NAT64-encoded loopback")
	}
}
