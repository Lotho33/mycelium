package main

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serveLanFailure starts serveLan on a real server, then takes the listener
// away under it — the error a permanent Accept failure produces. Returns the
// server, the report channel and the log the failure left behind.
func serveLanFailure(t *testing.T) (*http.Server, <-chan struct{}, *bytes.Buffer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	srv := &http.Server{Handler: http.NotFoundHandler()}
	stopped := make(chan struct{})
	go serveLan(srv, lis, stopped)

	// Let Serve reach Accept, then close the listener under it.
	conn, err := net.Dial("tcp", lis.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	conn.Close()
	if err := lis.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return srv, stopped, &logs
}

// A Serve error that is not http.ErrServerClosed means the listener is gone
// for good: the process has to reach the shutdown tail (stopServing,
// LuaPlugins.Shutdown, Redis.Close). Reporting it there is the whole point —
// a log.Fatalf here is os.Exit and skips all of it.
func TestServeLanFailureStillShutsDown_fix(t *testing.T) {
	srv, stopped, logs := serveLanFailure(t)

	// If serveLan exited the process instead, the test binary would die here
	// with the Fatalf, before any assertion.
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("serveLan never reported the stopped server: the shutdown tail would never run")
	}

	if !strings.Contains(logs.String(), "[server]") {
		t.Errorf("the Serve failure left no log: %q", logs.String())
	}
	// The failure lands on the same path a signal does: the tail still runs.
	rpc := &fakeGRPC{hang: make(chan struct{})}
	close(rpc.hang)
	stopServing(srv, rpc, func() {}, func() {})
}

// Control arm: a clean shutdown makes Serve return http.ErrServerClosed, which
// is not a failure. serveLan must not report it, or every stop would look like
// a crashed listener.
func TestServeLanCleanShutdownIsNotAFailure_fix(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	srv := &http.Server{Handler: http.NotFoundHandler()}
	stopped := make(chan struct{})
	go serveLan(srv, lis, stopped)

	conn, err := net.Dial("tcp", lis.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	conn.Close()
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case <-stopped:
		t.Error("a clean shutdown was reported as a Serve failure")
	case <-time.After(2 * time.Second):
	}
	if logs.String() != "" {
		t.Errorf("a clean shutdown was logged as a failure: %q", logs.String())
	}
}
