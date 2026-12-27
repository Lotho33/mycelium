package pileus

import (
	"context"
	"sync"
	"testing"
	"time"

	"mycelium/internal/engine"
)

// A progress callback that never returns: what resolveSender.progress does
// when a client stops reading the stream (grpc-go has no flow-control
// deadline and the stream's ctx stays alive).
type stuckProgress struct {
	release chan struct{}
	entered chan struct{}
}

func newStuckProgress() *stuckProgress {
	return &stuckProgress{release: make(chan struct{}), entered: make(chan struct{}, 8)}
}

func (s *stuckProgress) fn(_, _ string) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
}

func okResolve(context.Context, engine.ProgressFunc) (*ResolvedStream, error) {
	return &ResolvedStream{URL: "https://cdn.example/other.m3u8"}, nil
}

// An unrelated resolve completes within this window.
const unrelatedResolveBudget = 500 * time.Millisecond

// The unrelated resolve of another stream must finish while a caller of
// another flight is stuck in a progress callback.
func assertUnrelatedResolveRuns(t *testing.T) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := resolveShared(context.Background(), "p", "unrelated", false, nil, okResolve)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unrelated resolve: %v", err)
		}
	case <-time.After(unrelatedResolveBudget):
		t.Fatal("BUG: an unrelated resolve (other plugin/stream/profile) is blocked while one caller " +
			"is stuck in a progress callback: a joiner or publish must not hold resolveFlights.mu " +
			"across a stream.Send that never returns")
	}
}

// Long enough for the goroutine under test to reach the lock it must not
// hold. resolveFlights.callers cannot be used here: reading it needs the very
// group mu the bug pins.
func settle() { time.Sleep(100 * time.Millisecond) }

func awaitDone(t *testing.T, name string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: never finished", name)
	}
}

// publish() held f.mu across every subscriber callback, so a resolve whose
// progress went to a stuck client pinned f.mu: a caller joining the same
// flight then waited on it while holding the group's mu, freezing every other
// resolve in the process.
func TestResolveShared_StuckSubscriberDoesNotPinGroupLock(t *testing.T) {
	stuck := newStuckProgress()
	f := newFakeResolve()
	var once sync.Once
	// The client reads again: everything stuck on it completes. Called twice
	// on purpose (once here, once as cleanup) so a failing assertion above
	// still unwinds the goroutines.
	unstick := func() { once.Do(func() { close(stuck.release); close(f.release) }) }
	defer unstick()

	leaderDone := make(chan error, 1)
	go func() {
		_, _, _, err := resolveShared(context.Background(), "p", "sA", false, stuck.fn, f.run)
		leaderDone <- err
	}()
	<-stuck.entered // f.run emitted "sniff…": publish() is now inside stuck.fn

	joinDone := make(chan error, 1)
	go func() {
		_, _, _, err := resolveShared(context.Background(), "p", "sA", false, stuck.fn, f.run)
		joinDone <- err
	}()
	settle()

	assertUnrelatedResolveRuns(t)
	unstick()

	awaitDone(t, "joiner", joinDone)
	awaitDone(t, "leader", leaderDone)
	waitFlightsEmpty(t)
}

// The replay given to a late joiner also ran under f.mu (and the group's mu):
// a joiner whose own stream is stuck pinned both, again blocking every other
// resolve.
func TestResolveShared_StuckReplayDoesNotPinGroupLock(t *testing.T) {
	f := newFakeResolve()
	stuck := newStuckProgress()
	var once sync.Once
	unstick := func() { once.Do(func() { close(stuck.release); close(f.release) }) }
	defer unstick()

	leaderDone := make(chan error, 1)
	go func() {
		_, _, _, err := resolveShared(context.Background(), "p", "sB", false, func(string, string) {}, f.run)
		leaderDone <- err
	}()
	<-f.started // "sniff…" published, so a joiner gets a replay

	joinDone := make(chan error, 1)
	go func() {
		_, _, _, err := resolveShared(context.Background(), "p", "sB", false, stuck.fn, f.run)
		joinDone <- err
	}()
	<-stuck.entered // the joiner is inside its replay
	settle()

	assertUnrelatedResolveRuns(t)
	unstick()

	awaitDone(t, "joiner", joinDone)
	awaitDone(t, "leader", leaderDone)
	waitFlightsEmpty(t)
}
