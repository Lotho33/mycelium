package pileus

import (
	"context"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"mycelium/internal/engine"
)

// Marks every request with where its device is (engine.WithClientRemote):
// plugins read it through mycelium.context.client_remote().

// clientViaTailnet reports whether the request came through the tailnet:
// the device dialed this server's tailnet address (native gRPC), or says it
// did (x-http-host, also what the gRPC-web bridge sets from the browser's
// origin), or its own address is a tailnet one.
func clientViaTailnet(ctx context.Context) bool {
	if pr, ok := peer.FromContext(ctx); ok && pr.LocalAddr != nil {
		if host, _, err := net.SplitHostPort(pr.LocalAddr.String()); err == nil && isTailnetHost(host) {
			return true
		}
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("x-http-host"); len(vals) > 0 && vals[0] != "" {
			hint := strings.TrimSpace(vals[0])
			if i := strings.Index(hint, "://"); i >= 0 {
				hint = hint[i+3:]
			}
			hint, _, _ = strings.Cut(hint, "/")
			host := hint
			if h, _, err := net.SplitHostPort(hint); err == nil {
				host = h
			}
			if host != "" && isTailnetHost(host) {
				return true
			}
		}
	}
	return tailnetIP(net.ParseIP(peerIP(ctx)))
}

// clientCaps reads what the device says it can play (x-client-caps).
func clientCaps(ctx context.Context) engine.ClientCaps {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("x-client-caps"); len(vals) > 0 {
			return engine.ParseClientCaps(vals[0])
		}
	}
	return engine.ClientCaps{}
}

// withClientNet marks ctx with where the device is and what it can play.
func withClientNet(ctx context.Context) context.Context {
	return engine.WithClientCaps(engine.WithClientRemote(ctx, clientViaTailnet(ctx)), clientCaps(ctx))
}

func clientNetUnary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	return handler(withClientNet(ctx), req)
}

func clientNetStream(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	return handler(srv, &clientNetServerStream{ServerStream: ss, ctx: withClientNet(ss.Context())})
}

type clientNetServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *clientNetServerStream) Context() context.Context { return s.ctx }

// Viewer is who a link is resolved for: the profile, where its device is and
// what it can play.
type Viewer struct {
	ProfileID string
	Remote    bool
	Caps      string // engine.ClientCaps.String, "" when the device said nothing
}

func viewerFromCtx(ctx context.Context) Viewer {
	return Viewer{ProfileID: profileIDFromCtx(ctx), Remote: engine.ClientRemote(ctx), Caps: engine.ClientCapsFrom(ctx).String()}
}

// Context is ctx carrying v's device, for a resolve run outside its request.
func (v Viewer) Context(ctx context.Context) context.Context {
	return engine.WithClientCaps(engine.WithClientRemote(ctx, v.Remote), engine.ParseClientCaps(v.Caps))
}

// DeviceKey is the same for the devices a plugin can't tell apart: "" at home
// with nothing said about what it plays.
func (v Viewer) DeviceKey() string {
	k := ""
	if v.Remote {
		k += "\x00remote"
	}
	if v.Caps != "" {
		k += "\x00" + v.Caps
	}
	return k
}

// resolveFlightKeyCtx is resolveFlightKey kept apart by where the device is
// and what it can play: a plugin may answer a device outside home, or one
// without HDR, with another link (client_remote, client_caps), so a resolve
// started for one device is never handed to a different kind of device.
func resolveFlightKeyCtx(ctx context.Context, pluginID, streamID string) string {
	v := viewerFromCtx(ctx)
	return resolveFlightKey(pluginID, streamID, v.ProfileID) + v.DeviceKey()
}
