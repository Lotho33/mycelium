package pileus

import (
	"context"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// Clients that reach the server through its tailnet name/address get proxy
// URLs on that same name/address, even with a server_host override (a LAN
// or reverse-proxy address they may not reach from outside home).
func TestClientProxyBaseTailnet(t *testing.T) {
	t.Setenv("MYCELIUM_SERVER_HOST", "https://media.example.com")
	SetTailnetHostMatcher(func(h string) bool {
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		}
		return strings.EqualFold(h, "mycelium.tail1234.ts.net") || h == "100.101.102.103"
	})
	t.Cleanup(func() { SetTailnetHostMatcher(nil) })

	cases := []struct {
		name       string
		md         metadata.MD
		local      string
		wantScheme string
		wantHost   string
	}{
		{"web app over https on the tailnet name",
			metadata.Pairs("x-http-host", "mycelium.tail1234.ts.net", "x-http-scheme", "https"), "",
			"https", "mycelium.tail1234.ts.net"},
		{"tailnet name with explicit port",
			metadata.Pairs("x-http-host", "mycelium.tail1234.ts.net:8000", "x-http-scheme", "http"), "",
			"http", "mycelium.tail1234.ts.net:8000"},
		{"native client dialing the tailscale IP",
			metadata.MD{}, "100.101.102.103:50051",
			"http", "100.101.102.103:8000"},
		{"a LAN client gets the address it dialed, not server_host",
			metadata.Pairs("x-http-host", "192.168.1.10:8000", "x-http-scheme", "http"), "",
			"http", "192.168.1.10:8000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(context.Background(), c.md)
			if c.local != "" {
				ctx = peer.NewContext(ctx, &peer.Peer{Addr: fakeAddr("100.64.0.9:41000"), LocalAddr: fakeAddr(c.local)})
			}
			scheme, host := clientProxyBase(ctx)
			if scheme != c.wantScheme || host != c.wantHost {
				t.Fatalf("got %s://%s, want %s://%s", scheme, host, c.wantScheme, c.wantHost)
			}
		})
	}

	// Without remote access the client's own address still wins, with its
	// scheme: an https page never gets http URLs (mixed content).
	SetTailnetHostMatcher(nil)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-http-host", "mycelium.tail1234.ts.net", "x-http-scheme", "https"))
	if scheme, host := clientProxyBase(ctx); scheme+"://"+host != "https://mycelium.tail1234.ts.net" {
		t.Fatalf("matcher off: got %s://%s", scheme, host)
	}
}

// server_host only for clients that say nothing: e.g. Docker's bridge
// network, where the connection's local address is the container's.
func TestClientProxyBaseServerHostFallback(t *testing.T) {
	t.Setenv("MYCELIUM_SERVER_HOST", "192.168.1.10")
	bridge := peer.NewContext(metadata.NewIncomingContext(context.Background(), metadata.MD{}),
		&peer.Peer{Addr: fakeAddr("192.168.1.50:41000"), LocalAddr: fakeAddr("172.17.0.2:50051")})
	if scheme, host := clientProxyBase(bridge); scheme+"://"+host != "http://192.168.1.10:8000" {
		t.Fatalf("no hint behind a bridge: got %s://%s", scheme, host)
	}
	// The same client sending its address: that one, server_host or not.
	hinted := peer.NewContext(metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-http-host", "192.168.1.10:8000")),
		&peer.Peer{Addr: fakeAddr("192.168.1.50:41000"), LocalAddr: fakeAddr("172.17.0.2:50051")})
	if scheme, host := clientProxyBase(hinted); scheme+"://"+host != "http://192.168.1.10:8000" {
		t.Fatalf("hint behind a bridge: got %s://%s", scheme, host)
	}
	// Without server_host nor hint: the connection's local address.
	t.Setenv("MYCELIUM_SERVER_HOST", "")
	host := peer.NewContext(metadata.NewIncomingContext(context.Background(), metadata.MD{}),
		&peer.Peer{Addr: fakeAddr("192.168.1.50:41000"), LocalAddr: fakeAddr("192.168.1.10:50051")})
	if scheme, h := clientProxyBase(host); scheme+"://"+h != "http://192.168.1.10:8000" {
		t.Fatalf("host networking: got %s://%s", scheme, h)
	}
}

// A web page behind a reverse proxy on https://media.example.com/ (no port
// in Host): the proxy URLs stay on that origin, without server_host.
func TestClientProxyBaseReverseProxy(t *testing.T) {
	t.Setenv("MYCELIUM_SERVER_HOST", "")
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-http-host", "media.example.com", "x-http-scheme", "https"))
	if scheme, host := clientProxyBase(ctx); scheme+"://"+host != "https://media.example.com" {
		t.Fatalf("got %s://%s", scheme, host)
	}
}
