package managers

import (
	"testing"
)

// UpsertWireproxyEgress must not persist a wireproxy exit as enabled while its
// subprocess is down: ResolveEgressProxy would hand the browser service and the
// HLS relay a socks5://127.0.0.1:port nobody listens on, and wireproxy has no
// auto-restart, so nothing would ever retry it (the invariant SetEgressEnabled
// keeps). The exit has to stay in the registry as disabled instead: an unknown
// exit resolves to "direct", which would leak plugin traffic instead of failing
// closed.
func TestFixUpsertWireproxyStartFailureNotPersistedAsEnabled(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	// The wireproxy binary is missing: fork/exec fails.
	withFakeWireproxyBin(t, "/no-such-dir/no-such-wireproxy")

	if err := UpsertWireproxyEgress("wg1", validWG); err == nil {
		t.Fatal("upsert reported success although the wireproxy process did not start")
	}
	p := findEgressFixProfile(EgressProfiles(), "wg1")
	if p == nil {
		t.Fatal("wg1 gone from the registry: a failed upsert must leave a disabled exit, not an unknown one")
	}
	if p.Enabled {
		t.Errorf("wg1 persisted as Enabled although its process never started: %+v", *p)
	}
	if WireproxyRunning("wg1") {
		t.Fatal("wg1 tracked as running although the start failed")
	}
	if url, ok := ResolveEgressProxy("wg1"); ok {
		t.Errorf("ResolveEgressProxy(wg1) = %q,true; a profile nobody listens on must not resolve as an exit", url)
	}
}

// The happy path must survive the ordering change: an exit whose tunnel comes
// up is persisted as enabled, running, and resolves through its port.
func TestFixUpsertWireproxyStartSuccessPersistedEnabled(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wg1") })

	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	p := findEgressFixProfile(EgressProfiles(), "wg1")
	if p == nil || !p.Enabled {
		t.Fatalf("wg1 not persisted as enabled: %+v", p)
	}
	if !WireproxyRunning("wg1") {
		t.Fatal("tunnel not running after a successful upsert")
	}
	if url, ok := ResolveEgressProxy("wg1"); !ok || url != "socks5://127.0.0.1:1081" {
		t.Errorf("ResolveEgressProxy(wg1) = %q,%v; want socks5://127.0.0.1:1081,true", url, ok)
	}
}

// Re-uploading over an already-active exit: the start attempt stops the running
// process, so a failed start must drop the stored flag to disabled instead of
// leaving the exit enabled and dead.
func TestFixUpsertWireproxyReuploadFailureDisablesExistingExit(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wg1") })

	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("seed upsert: %v", err)
	}
	if !WireproxyRunning("wg1") {
		t.Fatal("expected the wireproxy tunnel running after the seed upsert")
	}

	withFakeWireproxyBin(t, "/no-such-dir/no-such-wireproxy")

	if err := UpsertWireproxyEgress("wg1", validWG); err == nil {
		t.Fatal("re-upsert reported success although the wireproxy process did not start")
	}
	p := findEgressFixProfile(EgressProfiles(), "wg1")
	if p == nil || p.Enabled {
		t.Fatalf("wg1 left enabled after a failed restart: %+v", p)
	}
	if WireproxyRunning("wg1") {
		t.Fatal("wg1 tracked as running although the restart failed")
	}
	if _, ok := ResolveEgressProxy("wg1"); ok {
		t.Error("ResolveEgressProxy(wg1) resolved although the tunnel is down")
	}
}
