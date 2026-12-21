package pileus

import (
	"context"
	"log"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// slowRPCUnary measures every unary RPC and logs the slow ones, so server-side
// latency can be told apart from network delay: the TV app saw ~1 s blips on
// GetContinueWatching and ListPlugins, and nothing recorded how long RPCs took.
const slowRPCThreshold = 500 * time.Millisecond

func slowRPCUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if slowRPCExcluded(info.FullMethod) {
		return handler(ctx, req)
	}
	start := time.Now()
	resp, err := handler(ctx, req)
	if ms := time.Since(start); ms > slowRPCThreshold {
		log.Printf("[pileus/slow] %s %d ms code=%s", methodWithoutPackage(info.FullMethod), ms.Milliseconds(), status.Code(err))
	}
	return resp, err
}

// slowRPCExcluded reports whether fullMethod is a long poll meant to block
// (PollRemote and friends), whose every wait would otherwise fill the log.
func slowRPCExcluded(fullMethod string) bool {
	i := strings.LastIndexByte(fullMethod, '/')
	return strings.Contains(fullMethod[i+1:], "Poll")
}

// methodWithoutPackage strips the leading slash and the package from a gRPC
// full method name: "/mycelium.MediaPipeline/PollRemote" → "MediaPipeline/PollRemote".
func methodWithoutPackage(fullMethod string) string {
	name := strings.TrimPrefix(fullMethod, "/")
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name
}
