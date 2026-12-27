package managers

import (
	"sync"
	"testing"
	"time"
)

// Two uploads while a process start is under way: the port of the first was
// only saved after its start, so the second was assigned the same one.
func TestFixUpsertWireproxyConcurrentUploadsGetDistinctPorts(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wga"); wireproxyStopProcess("wgb") })
	wireproxyApplyMu.Lock()
	var wg sync.WaitGroup
	for _, n := range []string{"wga", "wgb"} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = UpsertWireproxyEgress(n, validWG) }()
	}
	time.Sleep(200 * time.Millisecond)
	wireproxyApplyMu.Unlock()
	wg.Wait()
	a, b := findEgressFixProfile(EgressProfiles(), "wga"), findEgressFixProfile(EgressProfiles(), "wgb")
	if a == nil || b == nil {
		t.Fatalf("profile missing: %v %v", a, b)
	}
	if a.Port == b.Port {
		t.Fatalf("port %d assigned to two exits", a.Port)
	}
}

// A delete that arrives while the same exit is being uploaded must win: the
// upload used to save the profile back after it.
func TestFixDeleteDuringWireproxyUploadIsNotUndone(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wgd") })
	wireproxyApplyMu.Lock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = UpsertWireproxyEgress("wgd", validWG) }()
	time.Sleep(100 * time.Millisecond)
	go func() { defer wg.Done(); _ = DeleteEgressProfile("wgd") }()
	time.Sleep(100 * time.Millisecond)
	wireproxyApplyMu.Unlock()
	wg.Wait()
	if p := findEgressFixProfile(EgressProfiles(), "wgd"); p != nil {
		t.Fatalf("deleted exit is back: %+v", *p)
	}
}
