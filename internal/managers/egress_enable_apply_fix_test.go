package managers

import (
	"testing"
)

// seedDisabledWireproxy registers a wireproxy exit named wg1 on port 1081 with
// its .conf on disk and its subprocess running, then disables it, so the test
// starts from a stored, disabled profile that can be switched back on.
func seedDisabledWireproxy(t *testing.T) {
	t.Helper()
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("seed wireproxy egress: %v", err)
	}
	t.Cleanup(func() { wireproxyStopProcess("wg1") })
	if !WireproxyRunning("wg1") {
		t.Fatal("expected the wireproxy tunnel running after upsert")
	}
	if err := SetEgressEnabled("wg1", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if WireproxyRunning("wg1") {
		t.Fatal("expected the tunnel down after disable")
	}
}

func findEgressFixProfile(list []EgressProfile, name string) *EgressProfile {
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

// Enabling a wireproxy exit whose process cannot start must not be persisted as
// active: ResolveEgressProxy would hand the browser service and the HLS relay
// a socks5://127.0.0.1:port nobody listens on, wireproxy has no auto-restart to
// recover it, and the dashboard would show the exit as up.
func TestFixSetEgressEnabledWireproxyStartFailureNotPersisted(t *testing.T) {
	withTempSettings(t)
	seedDisabledWireproxy(t)

	// The wireproxy binary is missing: fork/exec fails.
	withFakeWireproxyBin(t, "/no-such-dir/no-such-wireproxy")

	if err := SetEgressEnabled("wg1", true); err == nil {
		t.Fatal("enable reported success although the wireproxy process did not start")
	}
	p := findEgressFixProfile(EgressProfiles(), "wg1")
	if p == nil {
		t.Fatal("wg1 gone from the registry")
	}
	if p.Enabled {
		t.Errorf("wg1 persisted as Enabled despite the failed start: %+v", *p)
	}
	if url, ok := ResolveEgressProxy("wg1"); ok {
		t.Errorf("ResolveEgressProxy(wg1) = %q,true; a profile nobody listens on must not resolve as an exit", url)
	}
}

// The happy path must survive the ordering change: a wireproxy exit that does
// come up is persisted as enabled and resolves through its port.
func TestFixSetEgressEnabledWireproxyStartSuccessPersisted(t *testing.T) {
	withTempSettings(t)
	seedDisabledWireproxy(t)

	if err := SetEgressEnabled("wg1", true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	p := findEgressFixProfile(EgressProfiles(), "wg1")
	if p == nil || !p.Enabled {
		t.Fatalf("wg1 not persisted as enabled: %+v", p)
	}
	if !WireproxyRunning("wg1") {
		t.Fatal("tunnel not running after a successful enable")
	}
	if url, ok := ResolveEgressProxy("wg1"); !ok || url != "socks5://127.0.0.1:1081" {
		t.Errorf("ResolveEgressProxy(wg1) = %q,%v; want socks5://127.0.0.1:1081,true", url, ok)
	}
}

// An enable whose process starts but whose registry save fails must leave no
// tunnel behind: the stored state stays disabled, so a live wireproxy bound to
// its port would be an exit the registry (and the dashboard) does not know
// about.
func TestFixSetEgressEnabledWireproxyPersistFailureStopsTunnel(t *testing.T) {
	withTempSettings(t)
	seedDisabledWireproxy(t)

	withUnwritableConfig(t)

	if err := SetEgressEnabled("wg1", true); err == nil {
		t.Fatal("enable reported success although the registry could not be saved")
	}
	if WireproxyRunning("wg1") {
		t.Fatal("tunnel left running although the enable was never persisted")
	}
	if _, ok := ResolveEgressProxy("wg1"); ok {
		t.Fatal("wg1 resolved as enabled although the enable was never persisted")
	}
}
