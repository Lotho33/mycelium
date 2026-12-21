package pileus

import (
	"bytes"
	"context"
	"log"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// captureStdLog redirects the standard logger into a buffer (timestamps off,
// so lines are exactly what the interceptor prints) and restores the previous
// output and flags afterwards.
func captureStdLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return buf
}

// slowHandler returns a unary handler that blocks for d, then hands back resp
// and err untouched.
func slowHandler(d time.Duration, resp any, err error) grpc.UnaryHandler {
	return func(ctx context.Context, req any) (any, error) {
		time.Sleep(d)
		return resp, err
	}
}

// An RPC slower than the threshold produces exactly one [pileus/slow] line
// with the package-less method name, the duration and the status code.
func TestSlowRPCUnary_LogsSlowRPC(t *testing.T) {
	buf := captureStdLog(t)
	info := &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/GetContinueWatching"}
	resp, err := slowRPCUnary(context.Background(), nil, info, slowHandler(600*time.Millisecond, "reply", nil))
	if resp != "reply" || err != nil {
		t.Fatalf("result = (%v, %v), want (\"reply\", nil)", resp, err)
	}
	line := strings.TrimSpace(buf.String())
	fields := strings.Fields(line)
	if len(fields) != 5 || fields[0] != "[pileus/slow]" ||
		fields[1] != "MediaPipeline/GetContinueWatching" || fields[3] != "ms" || fields[4] != "code=OK" {
		t.Fatalf("log line = %q, want \"[pileus/slow] MediaPipeline/GetContinueWatching <ms> ms code=OK\"", line)
	}
	ms, cerr := strconv.Atoi(fields[2])
	if cerr != nil || ms < 600 {
		t.Fatalf("logged duration = %q (parse: %v), want >= 600 ms", fields[2], cerr)
	}
}

// A fast RPC stays silent.
func TestSlowRPCUnary_QuietOnFastRPC(t *testing.T) {
	buf := captureStdLog(t)
	info := &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/ListPlugins"}
	if _, err := slowRPCUnary(context.Background(), nil, info, slowHandler(10*time.Millisecond, "reply", nil)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("10 ms RPC logged, want silence: %q", buf.String())
	}
}

// Long-poll methods are designed to block: even a 600 ms PollRemote is not logged.
func TestSlowRPCUnary_SkipsLongPollMethods(t *testing.T) {
	buf := captureStdLog(t)
	info := &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/PollRemote"}
	if _, err := slowRPCUnary(context.Background(), nil, info, slowHandler(600*time.Millisecond, "reply", nil)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("600 ms PollRemote logged, want silence: %q", buf.String())
	}
}

// The handler's response and error are returned unchanged, and a slow failing
// RPC is logged with the error's status code.
func TestSlowRPCUnary_PassesHandlerResultThrough(t *testing.T) {
	buf := captureStdLog(t)
	wantErr := status.Error(codes.NotFound, "profilo non trovato")
	info := &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/GetContinueWatching"}
	resp, err := slowRPCUnary(context.Background(), nil, info, slowHandler(600*time.Millisecond, "risposta", wantErr))
	if resp != "risposta" {
		t.Fatalf("response = %v, want \"risposta\" unchanged", resp)
	}
	if err != wantErr {
		t.Fatalf("error = %v, want the handler's error unchanged", err)
	}
	if line := strings.TrimSpace(buf.String()); !strings.Contains(line, "code=NotFound") {
		t.Fatalf("log line = %q, want it to carry code=NotFound", line)
	}
}
