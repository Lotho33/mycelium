//go:build !noremote

package remote

import (
	"context"
	"os"
	"testing"
	"time"
)

// The guard on Logout must not act on a detection cached up to externalTTL
// ago: a dashboard render can cache "no Tailscale on this machine" while the
// machine has none, and a tailscaled started inside the TTL would still look
// absent. The logout would then wipe the state dir of a node that is running.
func TestAuditLogoutWipesTheStateDirOnAStaleDetection(t *testing.T) {
	oldIfs, oldPTR := interfacesFn, lookupPTR
	t.Cleanup(func() { interfacesFn, lookupPTR = oldIfs, oldPTR })
	lookupPTR = func(string) string { return "" }

	// What the last detection saw: no Tailscale on this machine.
	ifs := []ifaceInfo{{Name: "lo", Up: true, Addrs: []string{"127.0.0.1/8"}}}
	interfacesFn = func() ([]ifaceInfo, error) { return ifs, nil }
	ext.Lock()
	ext.at, ext.val, ext.ok = time.Time{}, External{}, false
	ext.Unlock()
	if e, ok := DetectExternal(); ok {
		t.Fatalf("the detection under test found a Tailscale: %+v", e)
	}

	// Inside the TTL the machine's tailscaled comes up.
	ifs = []ifaceInfo{{Name: "tailscale0", Up: true, Addrs: []string{"100.101.102.103/32"}}}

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
