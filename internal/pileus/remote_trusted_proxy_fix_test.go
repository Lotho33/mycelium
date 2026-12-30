package pileus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// remoteTrusted decides with two halves: the caller's address (peerIP) and the
// address the server was reached at (clientProxyBase's host). The second is a
// claim the caller writes: x-http-host beats the bridge's hint and
// localHostName accepts any name without a dot. It is only sound while the
// first half is the caller itself. Behind a reverse proxy on another host the
// bridge cannot honour its X-Forwarded-For (trustedForwarder is loopback-only),
// so peerIP is the proxy's own private address — "home" to homeIP — and the
// claimed host is the only filter left: a machine on the internet picks its way
// into remoteTrusted by varying that one header. The bridge marks those
// requests (untrustedCallerHeader) so the check can fail closed.

// Same connection, same proxy, same forwarded address: only the claimed host
// changes. None of them may make the caller trusted.
func TestRemoteTrusted_HostClaimAloneIsNotHome(t *testing.T) {
	for _, host := range []string{"tv", "mycelium", "localhost", "192.168.1.5", "172.17.0.2"} {
		ctx := metadata.NewIncomingContext(
			peer.NewContext(context.Background(), &peer.Peer{Addr: fakeAddr("127.0.0.1:50051")}),
			metadata.Pairs(
				"x-forwarded-for", "192.168.1.20", // the bridge saw the proxy, not the caller
				"x-http-host", host, // the caller's own claim
				"x-caller-untrusted", "1"))
		if remoteTrusted(ctx) {
			t.Errorf("remoteTrusted = true for a caller behind an untrusted proxy claiming %q (peerIP %q)", host, peerIP(ctx))
		}
	}
}

// End to end through the bridge: a reverse proxy on another host of the LAN
// forwards for a client on the internet. The gRPC server sees the bridge on
// loopback and the proxy's address in X-Forwarded-For, so remoteTrusted must
// not accept the origin the caller wrote.
func TestServeGRPCWeb_CallersBehindUntrustedProxyAreNotTrusted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    string // the browser's own claim
		reqHost string // what it dialed, used when it claims nothing
		want    bool
	}{
		{"claims a bare name", "tv", "", false},
		{"claims a private address", "192.168.1.5", "", false},
		{"claims nothing, bridge derives Host", "", "tv", false},
		{"claims the public origin", "media.example.com", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotXFF, gotHost, gotMark string
			addr := startH2CServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotXFF = r.Header.Get("X-Forwarded-For")
				gotHost = r.Header.Get("X-Http-Host")
				gotMark = r.Header.Get("X-Caller-Untrusted")
				w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
			})
			setGRPCTarget(t, addr, false)
			initGRPCWebBridge()

			req := httptest.NewRequest(http.MethodPost, "/mycelium.MediaPipeline/SendRemoteCommand", strings.NewReader(""))
			req.Header.Set("Content-Type", "application/grpc-web+proto")
			if tc.host != "" {
				req.Header.Set("X-Http-Host", tc.host)
			}
			if tc.reqHost != "" {
				req.Host = tc.reqHost
			}
			req.Header.Set("X-Forwarded-For", "203.0.113.7") // the proxy's chain
			req.RemoteAddr = "192.168.1.20:41234"            // a proxy on the LAN, not loopback
			serveGRPCWeb(httptest.NewRecorder(), req)

			if gotXFF != "192.168.1.20" {
				t.Fatalf("X-Forwarded-For = %q, want the proxy 192.168.1.20 (its chain is not trusted)", gotXFF)
			}
			if gotMark == "" {
				t.Error("the bridge did not mark a request whose caller it cannot see")
			}
			// What the gRPC server gets: the bridge on loopback.
			ctx := metadata.NewIncomingContext(
				peer.NewContext(context.Background(), &peer.Peer{Addr: fakeAddr("127.0.0.1:50051")}),
				metadata.Pairs("x-forwarded-for", gotXFF, "x-http-host", gotHost, "x-caller-untrusted", gotMark))
			if got := remoteTrusted(ctx); got != tc.want {
				t.Errorf("remoteTrusted = %v, want %v (X-Http-Host %q, peerIP %q)", got, tc.want, gotHost, peerIP(ctx))
			}
		})
	}
}

// The mark must not widen or narrow the trusted cases: a caller whose address
// the server observes itself keeps its verdict, and a client cannot forge the
// mark on a request the bridge can vouch for.
func TestServeGRPCWeb_TrustedCallersAreUnaffected(t *testing.T) {
	for _, tc := range []struct {
		name        string
		remoteAddr  string
		inXFF       string
		httpHost    string
		forgedMark  string
		wantTrusted bool
	}{
		{"home browser on the LAN behind Docker's NAT", "172.17.0.1:9000", "", "192.168.1.5:8000", "", true},
		{"home browser through the loopback reverse proxy", "127.0.0.1:41234", "192.168.1.5", "mycelium.local", "", true},
		{"the same, with a forged mark from the client", "127.0.0.1:41234", "192.168.1.5", "mycelium.local", "1", true},
		{"home browser through the proxy on a public domain", "127.0.0.1:41234", "192.168.1.5", "media.example.com", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotMark, gotHost, gotXFF string
			addr := startH2CServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotMark = r.Header.Get("X-Caller-Untrusted")
				gotHost = r.Header.Get("X-Http-Host")
				gotXFF = r.Header.Get("X-Forwarded-For")
				w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
			})
			setGRPCTarget(t, addr, false)
			initGRPCWebBridge()

			req := httptest.NewRequest(http.MethodPost, "/mycelium.MediaPipeline/SendRemoteCommand", strings.NewReader(""))
			req.Header.Set("Content-Type", "application/grpc-web+proto")
			if tc.httpHost != "" {
				req.Header.Set("X-Http-Host", tc.httpHost)
			}
			if tc.inXFF != "" {
				req.Header.Set("X-Forwarded-For", tc.inXFF)
			}
			if tc.forgedMark != "" {
				req.Header.Set("X-Caller-Untrusted", tc.forgedMark)
			}
			req.RemoteAddr = tc.remoteAddr
			serveGRPCWeb(httptest.NewRecorder(), req)

			ctx := metadata.NewIncomingContext(
				peer.NewContext(context.Background(), &peer.Peer{Addr: fakeAddr("127.0.0.1:50051")}),
				metadata.Pairs("x-forwarded-for", gotXFF, "x-http-host", gotHost, "x-caller-untrusted", gotMark))
			if got := remoteTrusted(ctx); got != tc.wantTrusted {
				t.Errorf("remoteTrusted = %v, want %v (X-Forwarded-For %q, X-Http-Host %q, mark %q, peerIP %q)",
					got, tc.wantTrusted, gotXFF, gotHost, gotMark, peerIP(ctx))
			}
		})
	}
}
