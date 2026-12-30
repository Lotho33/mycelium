package managers

import "testing"

// Saving an exit again must not flip its off switch back on. The operator
// disables an exit with SetEgressEnabled and, later, edits what it points at
// (a fixed .conf, a new proxy URL): rebuilding the record from scratch would
// persist Enabled=true, hand ResolveEgressProxy an exit the operator switched
// off, and — for wireproxy — start a tunnel that nobody asked for. Turning an
// exit on and off stays SetEgressEnabled's job.

// Re-uploading a .conf over a disabled wireproxy exit saves the new config but
// must leave the exit off and its subprocess down.
func TestFixWireproxyReuploadKeepsDisabledExitOff(t *testing.T) {
	withTempSettings(t)
	seedDisabledWireproxy(t)

	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("re-upload: %v", err)
	}
	p := findEgressFixProfile(EgressProfiles(), "wg1")
	if p == nil {
		t.Fatal("wg1 gone from the registry")
	}
	if p.Enabled {
		t.Errorf("re-uploading the .conf revived the disabled exit: %+v", *p)
	}
	if !WireproxyConfigured("wg1") {
		t.Error("the uploaded .conf was not saved")
	}
	if WireproxyRunning("wg1") {
		t.Error("the .conf upload started the tunnel of an exit the operator disabled")
	}
	if url, ok := ResolveEgressProxy("wg1"); ok {
		t.Errorf("ResolveEgressProxy(wg1) = %q,true: plugin traffic leaves through an exit that is off", url)
	}
}

// Editing the URL of a disabled proxy exit updates the address without
// switching the exit back on.
func TestFixProxyURLEditKeepsDisabledExitOff(t *testing.T) {
	withTempSettings(t)
	if err := UpsertEgressProfile(EgressProfile{
		Name: "hetzner", Kind: "proxy", ProxyURL: "socks5://1.2.3.4:1080", Enabled: true,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := SetEgressEnabled("hetzner", false); err != nil {
		t.Fatalf("disable: %v", err)
	}

	if err := UpsertEgressProfile(EgressProfile{
		Name: "hetzner", Kind: "proxy", ProxyURL: "socks5://1.2.3.4:1081", Enabled: true,
	}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	p := findEgressFixProfile(EgressProfiles(), "hetzner")
	if p == nil {
		t.Fatal("hetzner gone from the registry")
	}
	if p.ProxyURL != "socks5://1.2.3.4:1081" {
		t.Errorf("edited proxy_url = %q, want socks5://1.2.3.4:1081", p.ProxyURL)
	}
	if p.Enabled {
		t.Errorf("editing the URL revived the disabled exit: %+v", *p)
	}
	if url, ok := ResolveEgressProxy("hetzner"); ok {
		t.Errorf("ResolveEgressProxy(hetzner) = %q,true: plugin traffic leaves through an exit that is off", url)
	}
}

// Control: the two paths must keep working for an exit that is on — a
// re-upload restarts its tunnel, a new proxy exit is stored enabled.
func TestFixEnabledExitsStillComeUpOnSave(t *testing.T) {
	withTempSettings(t)
	withTempWireproxyDir(t)
	withFakeWireproxyBin(t, sleeperScript(t))
	t.Cleanup(func() { wireproxyStopProcess("wg1") })

	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("seed upsert: %v", err)
	}
	if err := UpsertWireproxyEgress("wg1", validWG); err != nil {
		t.Fatalf("re-upload over an enabled exit: %v", err)
	}
	if p := findEgressFixProfile(EgressProfiles(), "wg1"); p == nil || !p.Enabled {
		t.Fatalf("wg1 not enabled after a re-upload: %+v", p)
	}
	if !WireproxyRunning("wg1") {
		t.Fatal("tunnel not running after a re-upload of an enabled exit")
	}
	if url, ok := ResolveEgressProxy("wg1"); !ok || url != "socks5://127.0.0.1:1081" {
		t.Errorf("ResolveEgressProxy(wg1) = %q,%v; want socks5://127.0.0.1:1081,true", url, ok)
	}

	if err := UpsertEgressProfile(EgressProfile{
		Name: "casa", Kind: "proxy", ProxyURL: "socks5://10.0.0.1:1080", Enabled: true,
	}); err != nil {
		t.Fatalf("add casa: %v", err)
	}
	if p := findEgressFixProfile(EgressProfiles(), "casa"); p == nil || !p.Enabled {
		t.Fatalf("a new proxy exit is not stored enabled: %+v", p)
	}
}
