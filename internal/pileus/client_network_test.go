package pileus

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"mycelium/internal/engine"
)

func ctxFrom(remote, local string, md map[string]string) context.Context {
	ctx := context.Background()
	p := &peer.Peer{}
	if remote != "" {
		p.Addr, _ = net.ResolveTCPAddr("tcp", remote)
	}
	if local != "" {
		p.LocalAddr, _ = net.ResolveTCPAddr("tcp", local)
	}
	ctx = peer.NewContext(ctx, p)
	if md != nil {
		ctx = metadata.NewIncomingContext(ctx, metadata.New(md))
	}
	return ctx
}

func TestClientViaTailnet(t *testing.T) {
	SetTailnetHostMatcher(func(h string) bool { return h == "100.64.0.10" || h == "mycelium.example.ts.net" })
	t.Cleanup(func() { SetTailnetHostMatcher(nil) })

	cases := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"home LAN", ctxFrom("10.0.0.164:5000", "10.0.0.204:50051", nil), false},
		{"dialed the tailnet address", ctxFrom("10.0.0.164:5000", "100.64.0.10:50051", nil), true},
		{"tailnet peer address", ctxFrom("100.64.0.20:5000", "172.17.0.2:50051", nil), true},
		{"tailnet IPv6 peer", ctxFrom("[fd7a:115c:a1e0::1]:5000", "", nil), true},
		{"web bridge, tailnet origin", ctxFrom("127.0.0.1:5000", "127.0.0.1:50051", map[string]string{"x-http-host": "https://mycelium.example.ts.net"}), true},
		{"web bridge, home origin", ctxFrom("127.0.0.1:5000", "127.0.0.1:50051", map[string]string{"x-http-host": "10.0.0.204:8000"}), false},
		{"web bridge, forwarded tailnet ip", ctxFrom("127.0.0.1:5000", "", map[string]string{"x-forwarded-for": "100.64.0.20"}), true},
	}
	for _, c := range cases {
		if got := clientViaTailnet(c.ctx); got != c.want {
			t.Errorf("%s: clientViaTailnet = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestClientNetUnaryMarksContext(t *testing.T) {
	SetTailnetHostMatcher(func(h string) bool { return h == "100.64.0.10" })
	t.Cleanup(func() { SetTailnetHostMatcher(nil) })
	var seen bool
	h := func(ctx context.Context, _ any) (any, error) { seen = engine.ClientRemote(ctx); return nil, nil }
	if _, err := clientNetUnary(ctxFrom("10.0.0.164:1", "100.64.0.10:50051", nil), nil, &grpc.UnaryServerInfo{}, h); err != nil || !seen {
		t.Errorf("tailnet call not marked remote (err %v)", err)
	}
	if _, _ = clientNetUnary(ctxFrom("10.0.0.164:1", "10.0.0.204:50051", nil), nil, &grpc.UnaryServerInfo{}, h); seen {
		t.Error("home call marked remote")
	}

	// Flights are kept apart: a resolve for a device at home is not shared
	// with one outside.
	home := resolveFlightKeyCtx(engine.WithClientRemote(context.Background(), false), "p", "s")
	away := resolveFlightKeyCtx(engine.WithClientRemote(context.Background(), true), "p", "s")
	if home == away || home != resolveFlightKey("p", "s", "") {
		t.Errorf("flight keys: home %q away %q", home, away)
	}
}

func TestClientCapsInContextAndFlightKey(t *testing.T) {
	var seen engine.ClientCaps
	h := func(ctx context.Context, _ any) (any, error) { seen = engine.ClientCapsFrom(ctx); return nil, nil }
	_, _ = clientNetUnary(ctxFrom("10.0.0.164:1", "10.0.0.204:50051", map[string]string{"x-client-caps": "hdr=1;hevc=1;h=2160"}), nil, &grpc.UnaryServerInfo{}, h)
	if !seen.Known || !seen.HDR || seen.MaxHeight != 2160 {
		t.Errorf("caps = %+v", seen)
	}
	_, _ = clientNetUnary(ctxFrom("10.0.0.164:1", "10.0.0.204:50051", nil), nil, &grpc.UnaryServerInfo{}, h)
	if seen.Known {
		t.Errorf("no header: %+v", seen)
	}
	tv := resolveFlightKeyCtx(engine.WithClientCaps(context.Background(), engine.ParseClientCaps("hdr=1;hevc=1;h=2160")), "p", "s")
	pc := resolveFlightKeyCtx(engine.WithClientCaps(context.Background(), engine.ParseClientCaps("hdr=0;hevc=1;h=1080")), "p", "s")
	old := resolveFlightKeyCtx(context.Background(), "p", "s")
	if tv == pc || tv == old || pc == old || old != resolveFlightKey("p", "s", "") {
		t.Errorf("flight keys not kept apart: %q %q %q", tv, pc, old)
	}
}
