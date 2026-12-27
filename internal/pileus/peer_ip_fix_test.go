package pileus

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// A reverse proxy on loopback — the deployment SECURITY.md and docs/WEB.md ask
// for — appends the browser's address to x-forwarded-for, so the chain holds
// whatever the client sent to the left of the real one. peerIP must take the
// rightmost non-trusted hop like internal/api's realIP does: with the leftmost
// one a remote client forges its own address, rotates pairingLimiter buckets
// and makes remoteTrusted() see a home peer.
func TestPeerIP_RightmostUntrustedXFFHop(t *testing.T) {
	xffCtx := func(pairs ...string) context.Context {
		return metadata.NewIncomingContext(
			peer.NewContext(context.Background(), &peer.Peer{Addr: fakeAddr("127.0.0.1:5555")}),
			metadata.Pairs(pairs...))
	}

	// Spoofed leftmost entry + the proxy-appended real client.
	if got := peerIP(xffCtx("x-forwarded-for", "192.168.1.5, 203.0.113.9")); got != "203.0.113.9" {
		t.Errorf("peerIP = %q, want the proxy-appended 203.0.113.9 (not the forged 192.168.1.5)", got)
	}
	// The single value the bridge sets must keep working.
	if got := peerIP(xffCtx("x-forwarded-for", "203.0.113.9")); got != "203.0.113.9" {
		t.Errorf("peerIP = %q, want 203.0.113.9", got)
	}
	// A chain that ends at the proxy itself: the last trusted hop is skipped.
	if got := peerIP(xffCtx("x-forwarded-for", "203.0.113.9, 127.0.0.1")); got != "203.0.113.9" {
		t.Errorf("peerIP = %q, want 203.0.113.9", got)
	}

	// Same chain, plus the local-address claim remoteTrusted judges the host by:
	// a client on the internet must not be trusted to drive a TV.
	ctx := xffCtx("x-forwarded-for", "192.168.1.5, 203.0.113.9", "x-http-host", "mycelium.local")
	if remoteTrusted(ctx) {
		t.Errorf("remoteTrusted = true for a 203.0.113.9 client claiming %q (peerIP %q)", "mycelium.local", peerIP(ctx))
	}
}

// End to end through the bridge: a browser on the internet reaching mycelium
// through a loopback reverse proxy sends its own X-Http-Host and X-Forwarded-For.
// The gRPC server must still see the browser's real address, so SendRemoteCommand
// answers not_lan instead of driving the TV.
func TestServeGRPCWeb_BehindProxyForwardsRealClientIP(t *testing.T) {
	var gotXFF, gotHost string
	addr := startH2CServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotXFF = r.Header.Get("X-Forwarded-For")
		gotHost = r.Header.Get("X-Http-Host")
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	})
	setGRPCTarget(t, addr, false)
	initGRPCWebBridge()

	req := httptest.NewRequest(http.MethodPost, "/mycelium.MediaPipeline/SendRemoteCommand", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/grpc-web+proto")
	req.Header.Set("X-Http-Host", "mycelium.local")               // the client's claim
	req.Header.Set("X-Forwarded-For", "192.168.1.5, 203.0.113.7") // forged entry + proxy-appended real one
	req.RemoteAddr = "127.0.0.1:41234"                            // the loopback reverse proxy
	serveGRPCWeb(httptest.NewRecorder(), req)

	// What the gRPC server sees: the bridge, so a loopback peer.
	ctx := metadata.NewIncomingContext(
		peer.NewContext(context.Background(), &peer.Peer{Addr: fakeAddr("127.0.0.1:50051")}),
		metadata.Pairs("x-forwarded-for", gotXFF, "x-http-host", gotHost))
	if remoteTrusted(ctx) {
		t.Errorf("internet client behind the reverse proxy is remoteTrusted (forwarded X-Forwarded-For %q, X-Http-Host %q, peerIP %q)",
			gotXFF, gotHost, peerIP(ctx))
	}
}

// The pairing limiter keys on the IPv6 /64, not on the address: one host holds
// a whole /64, so per-address buckets could be rotated freely.
func TestIPRateLimiter_IPv6SharesSlash64(t *testing.T) {
	l := newIPRateLimiter(60, 2) // burst 2, refill 1/s
	if !l.allow("2001:db8:1:2::1") {
		t.Fatal("first address of a /64 must get a bucket")
	}
	if !l.allow("2001:db8:1:2::ffff") {
		t.Fatal("another address of the same /64 must share the bucket")
	}
	if l.allow("2001:db8:1:2:abcd::9") {
		t.Fatal("a third address of the same /64 got a fresh bucket: the limiter is bypassable by rotating addresses")
	}
	if !l.allow("2001:db8:1:3::1") {
		t.Fatal("a different /64 must keep its own bucket")
	}
}

// The bucket table is capped: rotating source addresses must not grow it
// without bound (the sweep only drops buckets idle for 10 minutes).
func TestIPRateLimiter_CapsBucketTable(t *testing.T) {
	l := newIPRateLimiter(1<<20, 1) // burst 1, refill irrelevant here
	for i := 0; i < maxIPRateBuckets; i++ {
		if !l.allow(fmt.Sprintf("2001:db8:%x::1", i)) {
			t.Fatalf("bucket %d refused before the table was full", i)
		}
	}
	if l.allow("2001:db8:ffff::1") {
		t.Fatal("past the cap an address without a bucket must be refused until the sweep runs")
	}
}
