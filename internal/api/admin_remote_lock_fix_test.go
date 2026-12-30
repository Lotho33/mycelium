package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"mycelium/internal/managers"
)

// blockingRemote stalls Stop and Logout for hold, like the real Manager does
// while a node is closing against an unreachable control server (stopTimeout
// in internal/remote/tsnet.go, plus Logout's own timeout on top of it).
type blockingRemote struct {
	*fakeRemote
	hold    time.Duration
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingRemote(hold time.Duration) *blockingRemote {
	return &blockingRemote{
		fakeRemote: &fakeRemote{},
		hold:       hold,
		entered:    make(chan struct{}, 1),
		release:    make(chan struct{}),
	}
}

func (b *blockingRemote) wait() {
	b.entered <- struct{}{}
	<-b.release
}

func (b *blockingRemote) unblock() { b.once.Do(func() { close(b.release) }) }

func (b *blockingRemote) Stop() {
	b.wait()
	b.fakeRemote.Stop()
}

func (b *blockingRemote) Logout(context.Context) error {
	b.wait()
	b.fakeRemote.Logout(context.Background())
	return nil
}

func (b *blockingRemote) startCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.starts)
}

// runRemoteOp calls the handler in the background and returns a func that lets
// the node's Stop/Logout finish and waits for the handler. It returns once the
// handler is inside the blocking call, and it is always safe to call the
// returned func (also on a failure): the handler must never be left holding a
// lock.
func runRemoteOp(t *testing.T, b *blockingRemote, h http.HandlerFunc) func() {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/admin/remote/x", nil))
	}()
	release := func() { b.unblock(); <-done }
	t.Cleanup(release)
	<-b.entered
	return release
}

// probeRemoteStatus renders GET /admin/remote/status — the "remote" topic of
// the SSE watcher, which renders its topics one after the other — in the
// background and reports how long it waited, or blocked when it did not come
// back within the deadline. It releases the node and joins the render before
// returning, so nothing is left running when the test ends.
func probeRemoteStatus(b *blockingRemote, deadline time.Duration) (waited time.Duration, blocked bool) {
	rendered := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		getRemoteStatus(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/remote/status", nil))
		rendered <- time.Since(start)
	}()
	select {
	case waited = <-rendered:
	case <-time.After(deadline):
		blocked = true
	}
	// Let the node's Stop/Logout finish; a render that did not come back is
	// still waiting on remoteMu, so it is joined once the lock is free.
	b.unblock()
	if blocked {
		waited = <-rendered
	}
	return waited, blocked
}

// A node stopping must not freeze the status read: currentRemote() takes
// remoteMu, so it cannot be held across Stop.
func TestRemoteStatusDoesNotBlockWhileTheNodeStops(t *testing.T) {
	setupRemoteTest(t)
	b := newBlockingRemote(1500 * time.Millisecond)
	setRemoteAccess(b)
	release := runRemoteOp(t, b, disableRemote)

	waited, blocked := probeRemoteStatus(b, 750*time.Millisecond)
	release()
	if blocked {
		t.Fatal("GET /admin/remote/status did not come back within 750ms: it was blocked while the node's Stop was running")
	}
	if waited > 100*time.Millisecond {
		t.Fatalf("the status render waited %v on remoteMu (the node's Stop was still running)", waited)
	}
	if managers.Settings.GetBool(remoteEnabledKey, true) {
		t.Fatal("disable not persisted")
	}
}

// The same for the logout, which waits on the control server and then stops the
// node: two blocking calls inside one operation.
func TestRemoteStatusDoesNotBlockWhileTheNodeLogsOut(t *testing.T) {
	setupRemoteTest(t)
	b := newBlockingRemote(1500 * time.Millisecond)
	setRemoteAccess(b)
	managers.Settings.SaveInternal(map[string]any{remoteEnabledKey: "true"})
	release := runRemoteOp(t, b, logoutRemote)

	waited, blocked := probeRemoteStatus(b, 750*time.Millisecond)
	release()
	if blocked {
		t.Fatal("GET /admin/remote/status did not come back within 750ms: it was blocked during the logout")
	}
	if waited > 100*time.Millisecond {
		t.Fatalf("the status render waited %v on remoteMu during the logout", waited)
	}
	if b.logouts != 1 || b.startCount() != 1 {
		t.Fatalf("logout with the feature on: logouts=%d starts=%d", b.logouts, b.startCount())
	}
}

// Moving the lock must not drop the guarantee: two operations never interleave
// their node calls.
func TestRemoteOperationsStillSerialize(t *testing.T) {
	setupRemoteTest(t)
	b := newBlockingRemote(400 * time.Millisecond)
	setRemoteAccess(b)
	release := runRemoteOp(t, b, disableRemote)

	second := make(chan struct{})
	go func() {
		defer close(second)
		enableRemote(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/admin/remote/enable", nil))
	}()
	time.Sleep(150 * time.Millisecond)
	if n := b.startCount(); n != 0 {
		t.Fatalf("the second operation started the node while the first was still stopping (%d starts)", n)
	}
	release()
	<-second
	if n := b.startCount(); n != 1 {
		t.Fatalf("starts after both operations: %d", n)
	}
}
