package core

// Regression tests for two holes in the egress guards: an IPv6 literal with a
// zone ID (net.ParseIP rejects it, so it fell through to the name checks and
// was handed to the egress proxy) and a URL whose scheme is not http(s),
// which no host check applies to.

import (
	"context"
	"strings"
	"testing"
)

// "::ffff:127.0.0.1%lo" and friends name loopback, link-local, RFC1918 and
// ULA addresses; the zone must not make them pass for public names.
func TestAuditCheckProxiedHost_IPv6ZoneBypass(t *testing.T) {
	for _, h := range []string{
		"::ffff:127.0.0.1%lo",
		"::ffff:169.254.169.254%eth0",
		"::ffff:10.0.0.1%eth0",
		"::ffff:192.168.1.1%eth0",
		"fe80::1%eth0.1",
		"::1%lo",
		"fd00::1%eth0",
		// A zone that is not an address at all is still not a name.
		"::ffff:127.0.0.1%nosuchif",
		"127.0.0.1%lo",
	} {
		if err := checkProxiedHost(h); err == nil {
			t.Errorf("checkProxiedHost(%q) = nil, want refusal", h)
		}
	}
	// A zone on a public address stays public.
	if err := checkProxiedHost("2606:4700::1111%eth0"); err != nil {
		t.Errorf("checkProxiedHost(%q) = %v, want nil", "2606:4700::1111%eth0", err)
	}
}

// The same target must be refused before it reaches the proxy, not just by
// checkProxiedHost: ProxyDialer is what hands addr to the SOCKS5/HTTP proxy.
func TestAuditProxyDialerRefusesIPv6ZoneTarget(t *testing.T) {
	s := startFakeSOCKS5(t, fakeSOCKS5Cfg{})
	dial := ProxyDialer("socks5://" + s.addr)

	for _, addr := range []string{
		"[::ffff:127.0.0.1%lo]:8080",
		"[::ffff:169.254.169.254%eth0]:80",
		"[fe80::1%eth0.1]:443",
	} {
		_, err := dial(context.Background(), "tcp", addr)
		if err == nil {
			t.Errorf("dial(%s) succeeded, want refused", addr)
		} else if !strings.Contains(err.Error(), "refusing") {
			t.Errorf("dial(%s) error = %v, want refusal", addr, err)
		}
		select {
		case <-s.accepted:
			t.Errorf("blocked target %s still reached the proxy", addr)
		default:
		}
	}
}

// A URL that is not http(s) is not something the host checks mean anything
// for, yet CheckEgressURL hands it to the browser service verbatim.
func TestAuditCheckEgressURL_NonHTTPSchemeBypass(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		rawURL  string
		proxied bool
	}{
		{"file://93.184.216.34/etc/passwd", false},
		{"gopher://127.0.0.1:6379/_INFO", false},
		{"chrome://93.184.216.34/settings", false},
		{"ftp://93.184.216.34/pub", false},
		{"file://93.184.216.34/etc/passwd", true},
		{"gopher://93.184.216.34/x", true},
		{"chrome://93.184.216.34/version", true},
	}
	for _, tc := range cases {
		if err := CheckEgressURL(ctx, tc.rawURL, tc.proxied); err == nil {
			t.Errorf("CheckEgressURL(%q, proxied=%v) = nil, want unsupported-scheme error", tc.rawURL, tc.proxied)
		}
	}
	// http(s) is unaffected, whatever the case.
	for _, rawURL := range []string{"https://93.184.216.34/", "http://93.184.216.34/", "HTTPS://93.184.216.34/"} {
		for _, proxied := range []bool{false, true} {
			if err := CheckEgressURL(ctx, rawURL, proxied); err != nil {
				t.Errorf("CheckEgressURL(%q, proxied=%v) = %v, want nil", rawURL, proxied, err)
			}
		}
	}
}
