//go:build !noremote

package remote

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"tailscale.com/ipn/ipnstate"
)

// runningStatus is the backend status of a running node named
// mycelium.tail1234.ts.net, with the given certificate domains assigned to it.
func runningStatus(certDomains ...string) *ipnstate.Status {
	return &ipnstate.Status{
		BackendState: "Running",
		Self: &ipnstate.PeerStatus{
			DNSName:      "mycelium.tail1234.ts.net.",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.101.102.103")},
		},
		CertDomains: certDomains,
	}
}

// HTTPS is revocable: the control server can take the certificate domain away
// from this node (HTTPS disabled in the console, the domain given to another
// node). Carrying HTTPSReady over on an unchanged FQDN alone would leave the
// node claiming a certificate it no longer serves.
func TestSnapshotRevokesHTTPSReadyWhenTheCertDomainIsGone(t *testing.T) {
	fqdn := "mycelium.tail1234.ts.net"
	prev := Status{State: StateRunning, Hostname: "mycelium", FQDN: fqdn, HTTPSReady: true}
	if s := snapshot(runningStatus(fqdn), prev); !s.HTTPSReady {
		t.Fatal("readiness lost while the certificate domain is still assigned")
	}
	s := snapshot(runningStatus(), prev)
	if s.HTTPSReady {
		t.Fatalf("HTTPSReady stayed true with no certificate domain assigned: %+v", s)
	}
	if s.State != StateRunning || s.FQDN != fqdn || s.IPv4 != "100.101.102.103" {
		t.Fatalf("revoking readiness changed the node itself: %+v", s)
	}
}

// Once readiness is revoked the tailnet :80 handler must serve the page again
// instead of answering a permanent redirect to https://<fqdn>: a 301 is
// memorized by browsers, so it would keep sending clients to an https URL
// whose handshake no longer succeeds.
func TestRedirectHandlerStopsRedirectingOnceHTTPSIsRevoked(t *testing.T) {
	fqdn := "mycelium.tail1234.ts.net"
	prev := Status{State: StateRunning, Hostname: "mycelium", FQDN: fqdn, HTTPSReady: true}
	m := New(Config{})
	set := func(st *ipnstate.Status) {
		s := snapshot(st, prev)
		m.mu.Lock()
		m.status = s
		m.mu.Unlock()
	}
	do := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		m.redirectHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })).
			ServeHTTP(rec, httptest.NewRequest("GET", "http://"+fqdn+"/app/", nil))
		return rec
	}

	set(runningStatus(fqdn))
	m.mu.Lock()
	ready := m.status.HTTPSReady
	m.mu.Unlock()
	if !ready {
		t.Fatal("the certificate domain is assigned: HTTPS should be ready")
	}
	if rec := do(); rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("while ready, the handler must redirect: %d", rec.Code)
	}

	set(runningStatus())
	if rec := do(); rec.Code != 299 {
		t.Fatalf("after the certificate domain was taken away: %d (Location %q)", rec.Code, rec.Header().Get("Location"))
	}
}
