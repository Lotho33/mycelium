//go:build !noremote

package remote

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// failedNode starts a node whose run really fails: its state directory can't
// be created (its parent is a plain file), which is what an expired auth key,
// a deadman timeout or a busy port do — fail records the error and run leaves
// with its ctx still alive, so the reset on the way out never runs.
func failedNode(t *testing.T) *Manager {
	t.Helper()
	oldFn := hostTailscale
	hostTailscale = func() string { return "" } // no separate Tailscale: run goes on
	t.Cleanup(func() { hostTailscale = oldFn })

	block := filepath.Join(t.TempDir(), "block")
	if err := os.WriteFile(block, []byte("no directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(Config{Dir: filepath.Join(block, "tailscale"), Hostname: "mycelium"})
	m.Start(Options{Hostname: "mycelium"})
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("il nodo non ha finito di partire")
	}
	return m
}

// A node that failed to start is gone: once the operator disables it, it has
// to be reported as disabled and not as the old error forever. The dashboard
// only falls back to the Tailscale already on the machine on disabled or
// host_tailscale, so a stuck error hides that address too.
func TestFailedNodeIsReportedAsStoppedOnceDisabled(t *testing.T) {
	m := failedNode(t)
	if s := m.Status(); s.State != StateError || s.Err == "" {
		t.Fatalf("l'errore di avvio non è stato registrato: %+v", s)
	}
	m.Stop()
	if s := m.Status(); s.State != StateDisabled {
		t.Fatalf("dopo Stop il nodo è riportato come %q (%s), non disattivato: la dashboard mostra l'errore per sempre", s.State, s.Err)
	}
}

// The error of a failed start is what the operator acts on ("Riprova"): it has
// to stay until the node is stopped, not be wiped by the run leaving.
func TestFailedStartKeepsItsErrorUntilTheNodeIsStopped(t *testing.T) {
	m := failedNode(t)
	if s := m.Status(); s.State != StateError || s.Err == "" {
		t.Fatalf("l'errore di avvio non è stato registrato: %+v", s)
	}
}
