package api

import (
	"net/http"
	"testing"

	"mycelium/internal/managers"
)

// POST /admin/egress only carries {name,kind,proxy_url}: the dashboard never
// sends an `enabled` field, so saving an exit again must not flip a disabled
// one back on — the operator would get plugin traffic leaving through an exit
// they switched off. Toggling stays POST /admin/egress/{name}/enabled.
func TestFixUpsertEgressDoesNotReviveDisabledExit(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)
	seedEgressProfiles(t, managers.EgressProfile{
		Name: "hetzner", Kind: "proxy", ProxyURL: "socks5://1.2.3.4:1080", Enabled: false,
	})

	rec := egressCall(t, mux, http.MethodPost, "/admin/egress", "application/json",
		`{"name":"hetzner","kind":"proxy","proxy_url":"socks5://1.2.3.4:1081"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d (%s)", rec.Code, rec.Body.String())
	}
	row, ok := findEgressRow(decodeProfiles(t, rec), "hetzner")
	if !ok {
		t.Fatal("hetzner gone from the registry")
	}
	if row["proxy_url"] != "socks5://1.2.3.4:1081" {
		t.Errorf("proxy_url = %v, want the edited socks5://1.2.3.4:1081", row["proxy_url"])
	}
	if row["enabled"] != false {
		t.Errorf("editing the URL revived the disabled exit: %v", row)
	}
	if url, ok := managers.ResolveEgressProxy("hetzner"); ok {
		t.Errorf("ResolveEgressProxy(hetzner) = %q,true: plugin traffic leaves through an exit that is off", url)
	}

	// Control: a profile that is not in the registry yet is created enabled.
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress", "application/json",
		`{"name":"casa","kind":"proxy","proxy_url":"socks5://10.0.0.1:1080"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("add casa: status %d (%s)", rec.Code, rec.Body.String())
	}
	if row, ok := findEgressRow(decodeProfiles(t, rec), "casa"); !ok || row["enabled"] != true {
		t.Errorf("casa row = %v, want a new enabled exit", row)
	}
}
