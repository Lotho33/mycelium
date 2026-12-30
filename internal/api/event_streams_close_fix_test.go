package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// An open dashboard used to hold http.Server.Shutdown until its deadline: its
// SSE responses end only when the page goes away.
func TestCloseEventStreamsLetsShutdownFinish_fix(t *testing.T) {
	t.Cleanup(func() { eventStreamsClosed, closeEventStreamsOnce = make(chan struct{}), sync.Once{} })
	origTopics, origTick := adminTopics, adminEventsTick
	adminTopics, adminEventsTick = map[string]http.HandlerFunc{}, 10*time.Millisecond
	t.Cleanup(func() {
		// The watcher ends one tick after its last page: it must be gone before
		// what it reads is put back.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			adminEvents.mu.Lock()
			run := adminEvents.run
			adminEvents.mu.Unlock()
			if !run {
				adminTopics, adminEventsTick = origTopics, origTick
				return
			}
		}
		t.Error("the watcher outlived its last page")
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/events", getAdminEvents)
	mux.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
		streamLogSSE(w, r, func() ([]string, int64) { return []string{"line"}, 1 })
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer srv.CloseClientConnections() // a failed run must not hang in Close
	for _, path := range []string{"/events", "/logs"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	CloseEventStreams()
	CloseEventStreams() // harmless twice
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Config.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown held by the open streams: %v", err)
	}
}
