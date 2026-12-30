package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fakeGRPC struct{ hang, forced chan struct{} }

func (f *fakeGRPC) GracefulStop() { <-f.hang }
func (f *fakeGRPC) Stop()         { close(f.forced); close(f.hang) }

// Docker's default stop timeout.
const dockerStop = 10 * time.Second

// With everything stuck — a request, the tailnet node, an RPC — the waits must
// still leave time to close the plugins and Redis before Docker kills us.
func TestStopServingIsBounded_fix(t *testing.T) {
	if total := httpGrace + grpcGrace; total > dockerStop-2*time.Second {
		t.Errorf("the waits add up to %s, Docker allows %s", total, dockerStop)
	}
	prevHTTP, prevGRPC := httpGrace, grpcGrace
	httpGrace, grpcGrace = 300*time.Millisecond, 100*time.Millisecond
	defer func() { httpGrace, grpcGrace = prevHTTP, prevGRPC }()

	inside, cut := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inside)
		<-r.Context().Done()
		close(cut)
	}))
	go http.Get(srv.URL)
	<-inside
	rpc := &fakeGRPC{hang: make(chan struct{}), forced: make(chan struct{})}
	release := make(chan struct{})
	defer close(release)
	streams := false

	start := time.Now()
	stopServing(srv.Config, rpc, func() { streams = true }, func() { <-release })
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s", d)
	}
	if !streams {
		t.Error("event streams not closed")
	}
	select {
	case <-cut:
	case <-time.After(2 * time.Second):
		t.Error("the stuck request was left open")
	}
	select {
	case <-rpc.forced:
	default:
		t.Error("the stuck RPC was left open")
	}
}

// A short request under way is let finish.
func TestStopServingLetsRequestsFinish(t *testing.T) {
	inside := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inside)
		time.Sleep(200 * time.Millisecond)
		w.Write([]byte("ok"))
	}))
	got := make(chan int, 1)
	go func() {
		resp, err := http.Get(srv.URL)
		if err != nil {
			got <- 0
			return
		}
		resp.Body.Close()
		got <- resp.StatusCode
	}()
	<-inside
	rpc := &fakeGRPC{hang: make(chan struct{})}
	close(rpc.hang)
	stopServing(srv.Config, rpc, func() {}, func() {})
	if code := <-got; code != http.StatusOK {
		t.Fatalf("request cut: %d", code)
	}
}
