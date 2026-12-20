//go:build !noremote

package remote

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// stillClosingNode builds a manager whose node is "still closing": the run
// was cancelled but its done hasn't closed yet, because srv.Close is stuck
// (an unreachable control server, for example). release lets the test let
// the node finish. The fake run reports the node as gone on the way out,
// like the real one.
func stillClosingNode(t *testing.T) (*Manager, func(), chan struct{}) {
	t.Helper()
	old := stopTimeout
	stopTimeout = 50 * time.Millisecond
	t.Cleanup(func() { stopTimeout = old })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var releaseOnce sync.Once
	release := make(chan struct{})
	releaseIt := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseIt)

	m := New(Config{Dir: t.TempDir(), Hostname: "mycelium"})
	m.mu.Lock()
	m.cancel, m.done = cancel, done
	m.status = Status{State: StateRunning, Hostname: "mycelium"}
	m.mu.Unlock()

	go func() {
		<-ctx.Done()
		<-release
		m.mu.Lock()
		if m.done == done && ctx.Err() != nil {
			m.status = Status{State: StateDisabled, Hostname: m.cfg.Hostname, ControlURL: m.cfg.ControlURL}
		}
		m.mu.Unlock()
		close(done)
	}()
	return m, releaseIt, done
}

// Stop gives up waiting after the bound while the node is still closing: it
// must not report the node as gone. Doing so would let Start open a second
// tsnet.Server on the same Dir and Logout wipe the Dir under the node.
func TestStopDoesNotReportAStillClosingNodeAsGone(t *testing.T) {
	m, release, done := stillClosingNode(t)
	m.Stop() // the bound expires: the node is still closing
	if s := m.Status(); s.State == StateDisabled {
		t.Fatalf("Stop gave up and reported the node as gone (state %q) while it was still closing", s.State)
	}
	release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never finished closing")
	}
	if s := m.Status(); s.State != StateDisabled {
		t.Fatalf("the node is not reported as gone once it closed: %+v", s)
	}
}

// Logout must not wipe the state dir while the node is still closing: the
// node may still write its state there, and a Start right after would open
// a second tsnet.Server on it. It has to report an error instead; once the
// node is really gone, the logout goes through.
func TestLogoutDoesNotWipeTheStateDirWhileTheNodeIsStillClosing(t *testing.T) {
	m, release, done := stillClosingNode(t)
	state := filepath.Join(m.cfg.Dir, "tailscaled.state")
	if err := os.WriteFile(state, []byte("node key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Logout(context.Background()); err == nil {
		t.Fatal("Logout reported success while the node was still closing")
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatal("Logout wiped the state dir under the still-closing node")
	}
	release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never finished closing")
	}
	if err := m.Logout(context.Background()); err != nil {
		t.Fatalf("logout after the node closed: %v", err)
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("the state dir survived a successful logout")
	}
}

// Start must not open a second tsnet.Server on the same state dir while the
// first node is still closing (tsnet takes no lock on the Dir). It has to
// refuse instead.
func TestStartDoesNotOpenASecondNodeWhileTheFirstIsStillClosing(t *testing.T) {
	// Keep a (hypothetical) second node harmless: while a separate
	// Tailscale is up, run waits instead of starting tsnet.
	oldFn := hostTailscale
	hostTailscale = func() string { return "tailscale0" }
	t.Cleanup(func() { hostTailscale = oldFn })

	m, _, done := stillClosingNode(t)
	m.Stop() // gave up waiting: the node is still closing
	m.Start(Options{Hostname: "mycelium-2"})

	// If a second node was started anyway (the bug), stop it before
	// asserting so nothing leaks out of the test.
	m.mu.Lock()
	cur, cancel := m.done, m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		select {
		case <-cur:
		case <-time.After(2 * time.Second):
		}
	}

	m.mu.Lock()
	d, state := m.done, m.status.State
	m.mu.Unlock()
	if d != done || state == StateStarting {
		t.Fatalf("Start opened a second node on the same state dir while the first was still closing (state %q)", state)
	}
}
