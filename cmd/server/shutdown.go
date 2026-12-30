package main

import (
	"context"
	"log"
	"net/http"
	"time"
)

// Docker kills the container 10 s after asking it to stop, whatever is still
// running: the waits below add up to 7 s, so closing the plugins and Redis
// always gets its turn. Vars so tests can shrink them.
var (
	// httpGrace is for requests under way: playing segments, admin writes. The
	// tailnet node closes meanwhile, within the same time.
	httpGrace = 5 * time.Second
	// grpcGrace is for RPCs under way, once HTTP is closed.
	grpcGrace = 2 * time.Second
)

// grpcStopper is what stopServing needs of *grpc.Server.
type grpcStopper interface {
	GracefulStop()
	Stop()
}

// stopServing closes everything clients are connected to, in at most
// httpGrace+grpcGrace. closeStreams ends the responses that never end by
// themselves (the dashboard's event streams): Shutdown would wait for them
// until its deadline. stopRemote closes the tailnet node.
func stopServing(srv *http.Server, rpc grpcStopper, closeStreams, stopRemote func()) {
	ctx, cancel := context.WithTimeout(context.Background(), httpGrace)
	defer cancel()

	closeStreams()
	remoteDone := make(chan struct{})
	go func() {
		defer close(remoteDone)
		stopRemote()
	}()

	srv.SetKeepAlivesEnabled(false)
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("[server] requests still open after %s, closing them: %v", httpGrace, err)
		_ = srv.Close()
	}
	// Before the gRPC server stops: the tailnet listeners serve it too.
	select {
	case <-remoteDone:
	case <-ctx.Done():
		log.Printf("[server] tailnet node still closing after %s, going on", httpGrace)
	}

	// GracefulStop sends HTTP/2 GOAWAY instead of cutting connections; bounded
	// so a long-lived RPC can't hang shutdown.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		rpc.GracefulStop()
	}()
	select {
	case <-stopped:
	case <-time.After(grpcGrace):
		log.Printf("[pileus] graceful stop timed out after %s, forcing", grpcGrace)
		rpc.Stop()
	}
}
