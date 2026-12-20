package managers

import (
	"os"
	"path/filepath"
	"testing"
)

// withUnwritableConfig makes every Settings save fail: configPath sits under
// a regular file, so MkdirAll/WriteFile can never succeed — even when tests
// run as root, where a chmod-based read-only trick would be ineffective.
// Settings.data keeps whatever was loaded before, so the egress registry is
// still readable while unwritable.
func withUnwritableConfig(t *testing.T) {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}
	old := configPath
	configPath = filepath.Join(blocker, "config.json")
	t.Cleanup(func() { configPath = old })
}

// A delete whose save failed must report the error: returning nil leaves the
// exit in the registry while the admin believes it is gone, and plugin traffic
// keeps leaving through it.
func TestFixDeleteEgressProfileReportsPersistFailure(t *testing.T) {
	withTempSettings(t)
	if err := UpsertEgressProfile(EgressProfile{Name: "warp", Kind: "warp", ProxyURL: "socks5://1.1.1.1:1080", Enabled: true}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	withUnwritableConfig(t)

	if err := DeleteEgressProfile("warp"); err == nil {
		t.Fatal("delete reported success although the registry could not be saved")
	}
	if u, ok := ResolveEgressProxy("warp"); u != "socks5://1.1.1.1:1080" || !ok {
		t.Fatalf("warp after failed delete: %q,%v; want it still resolving through the exit the admin thought was deleted", u, ok)
	}
}

// Same for the enabled toggle: a failed save must not be reported as success,
// or the admin thinks an exit is disabled while it stays active.
func TestFixSetEgressEnabledReportsPersistFailure(t *testing.T) {
	withTempSettings(t)
	if err := UpsertEgressProfile(EgressProfile{Name: "warp", Kind: "warp", ProxyURL: "socks5://1.1.1.1:1080", Enabled: true}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	withUnwritableConfig(t)

	if err := SetEgressEnabled("warp", false); err == nil {
		t.Fatal("disable reported success although the registry could not be saved")
	}
	if u, ok := ResolveEgressProxy("warp"); u != "socks5://1.1.1.1:1080" || !ok {
		t.Fatalf("warp after failed disable: %q,%v; want the profile still enabled", u, ok)
	}
}

// Disabling a wireproxy exit whose save failed must not tear the tunnel down
// either: the flag would stay enabled on disk and ReapplyWireproxyAtBoot would
// bring the tunnel back at the next boot.
func TestFixSetEgressEnabledWireproxyDisableReportsPersistFailure(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wg1") })

	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("seed wireproxy egress: %v", err)
	}
	if !WireproxyRunning("wg1") {
		t.Fatal("expected the wireproxy tunnel running after upsert")
	}

	withUnwritableConfig(t)

	if err := SetEgressEnabled("wg1", false); err == nil {
		t.Fatal("disable reported success although the registry could not be saved")
	}
	if !WireproxyRunning("wg1") {
		t.Fatal("tunnel stopped although the disable was never persisted")
	}
	if _, ok := ResolveEgressProxy("wg1"); !ok {
		t.Fatal("wg1 resolved as disabled although the disable was never persisted")
	}
}

// A wireproxy upsert whose registry save failed must not start the tunnel:
// the profile would be invisible to the dashboard and lost at restart, with
// an orphan process bound to its port.
func TestFixUpsertWireproxyEgressReportsPersistFailure(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wg1") })

	withUnwritableConfig(t)

	if err := UpsertWireproxyEgress("wg1", validWG); err == nil {
		t.Fatal("upsert reported success although the registry could not be saved")
	}
	for _, p := range EgressProfiles() {
		if p.Name == "wg1" {
			t.Fatal("wg1 in the registry although the save failed")
		}
	}
	if WireproxyRunning("wg1") {
		t.Fatal("tunnel started although the profile was never persisted")
	}
}
