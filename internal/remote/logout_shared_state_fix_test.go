//go:build !noremote

package remote

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// externalNode is a Tailscale of this machine outside mycelium (a
// tailscaled container or the host's own): in the appliance stacks its state
// is mycelium's data/tailscale (docs/remote-access.md, "A Tailscale already
// on the machine").
func externalNode(t *testing.T) {
	t.Helper()
	fakeInterfaces(t, []ifaceInfo{{Name: "tailscale0", Up: true, Addrs: []string{"100.101.102.103/32"}}},
		func(string) string { return "" })
}

// parkedState is the other node's state inside the shared dir.
func parkedState(t *testing.T, m *Manager) string {
	t.Helper()
	state := filepath.Join(m.cfg.Dir, "tailscaled.state")
	if err := os.WriteFile(state, []byte("private key of the machine's tailscaled"), 0o600); err != nil {
		t.Fatal(err)
	}
	return state
}

// waitingNode builds a manager whose node is started and waiting for the
// other Tailscale to go away (StateHostTailscale): run hasn't created the
// state dir yet and m.lc is nil, like the real one.
func waitingNode(t *testing.T) *Manager {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m := New(Config{Dir: t.TempDir(), Hostname: "mycelium"})
	m.mu.Lock()
	m.cancel, m.done = cancel, done
	m.status = Status{State: StateHostTailscale, Hostname: "mycelium", Err: "tailscale0"}
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		m.mu.Lock()
		if m.done == done && ctx.Err() != nil {
			m.status = Status{State: StateDisabled, Hostname: m.cfg.Hostname, ControlURL: m.cfg.ControlURL}
		}
		m.mu.Unlock()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	return m
}

// With no node of mycelium's own running (m.lc == nil) and another Tailscale
// on the machine, the state dir belongs to that daemon: Logout must report an
// error, not delete the private key of a node that is still using it.
func TestAuditLogoutWipesTheStateDirOfTheExternalTailscale(t *testing.T) {
	externalNode(t)
	m := New(Config{Dir: t.TempDir(), Hostname: "mycelium"}) // never started
	m.mu.Lock()
	m.status = Status{State: StateDisabled, Hostname: "mycelium"}
	m.mu.Unlock()
	state := parkedState(t, m)

	if err := m.Logout(context.Background()); err == nil {
		t.Fatalf("Logout reported success while another Tailscale owns %s", m.cfg.Dir)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("Logout deleted %s: the state dir of the Tailscale running on this machine was wiped under it", state)
	}
}

// Same with the node waiting in StateHostTailscale: the manager already knows
// the dir is not its (that's why the node hasn't started), and it must not
// wipe it anyway.
func TestAuditLogoutWipesTheStateDirWhileWaitingForTheExternalTailscale(t *testing.T) {
	externalNode(t)
	m := waitingNode(t)
	state := parkedState(t, m)

	if err := m.Logout(context.Background()); err == nil {
		t.Fatalf("Logout reported success while the node was waiting for the external Tailscale")
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("Logout deleted %s while the node was waiting for the external Tailscale that owns it", state)
	}
}

// Once the other Tailscale is gone, the dir is free again and the logout goes
// through (the state mycelium left behind is wiped).
func TestAuditLogoutWipesTheStateDirOnceTheExternalTailscaleIsGone(t *testing.T) {
	externalNode(t)
	m := New(Config{Dir: t.TempDir(), Hostname: "mycelium"})
	m.mu.Lock()
	m.status = Status{State: StateDisabled, Hostname: "mycelium"}
	m.mu.Unlock()
	state := parkedState(t, m)

	fakeInterfaces(t, []ifaceInfo{{Name: "lo", Up: true, Addrs: []string{"127.0.0.1/8"}}},
		func(string) string { return "" })

	if err := m.Logout(context.Background()); err != nil {
		t.Fatalf("logout with no other Tailscale on the machine: %v", err)
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("the state dir survived a successful logout")
	}
}
