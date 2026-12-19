package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mycelium/internal/managers"
)

// http_profile is admin-settable (allowlisted in managers.Settings, and
// saveSettings rebuilds the upstream clients when it changes): the runtime
// must honour the saved value, not only the MYCELIUM_HTTP_PROFILE env var.
func TestSaveSettings_HttpProfileAppliesLive(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer relay.Close()
	useRelay(t, relay.URL, "")
	t.Setenv("MYCELIUM_HTTP_PROFILE", "")

	// Precondition: browser service configured, no profile forced → relay path.
	if !relayEnabled() {
		t.Fatal("precondition: relay should be enabled with a browser service and no profile")
	}
	if _, ok := newUpstreamTransport(upstreamTransportOpts{}).(*relayRoundTripper); !ok {
		t.Fatal("precondition: the upstream transport should be the browser relay")
	}

	// The admin saves http_profile=standard from the dashboard.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"http_profile":"standard"}`))
	saveSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("saveSettings: status %d %s", rec.Code, rec.Body.String())
	}
	t.Cleanup(func() {
		// Don't leak the profile into sibling tests.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/settings/save",
			strings.NewReader(`{"http_profile":""}`))
		saveSettings(rec, req)
	})

	// The saved setting must force the direct path at runtime.
	if relayEnabled() {
		t.Error("the relay is still enabled after saving http_profile=standard")
	}
	if _, ok := newUpstreamTransport(upstreamTransportOpts{}).(directTransport); !ok {
		t.Error("the upstream transport is not direct after saving http_profile=standard")
	}
	// And the dashboard must report it.
	info := httptest.NewRecorder()
	getAdminInfo(info, httptest.NewRequest(http.MethodGet, "/admin/info", nil))
	var d map[string]any
	_ = json.Unmarshal(info.Body.Bytes(), &d)
	if d["http_profile"] != "standard" {
		t.Errorf("/admin/info http_profile = %v, want \"standard\"", d["http_profile"])
	}
}

// The env var keeps priority when it forces standard; otherwise the saved
// setting decides. Anything else leaves the relay enabled.
func TestHttpProfile_EnvPriorityAndSettingFallback(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer relay.Close()
	useRelay(t, relay.URL, "")
	t.Cleanup(func() { managers.Settings.SetInMemory("http_profile", "") })

	for _, c := range []struct {
		env, setting string
		wantStandard bool
	}{
		{"standard", "browser", true}, // env wins
		{"", "standard", true},        // the saved setting is honoured
		{"", "browser", false},        // non-standard setting: relay stays
		{"", "", false},               // nothing set: relay stays
	} {
		t.Setenv("MYCELIUM_HTTP_PROFILE", c.env)
		managers.Settings.SetInMemory("http_profile", c.setting)
		if got := httpProfileStandard(); got != c.wantStandard {
			t.Errorf("env=%q setting=%q: httpProfileStandard() = %v, want %v", c.env, c.setting, got, c.wantStandard)
		}
		if got := relayEnabled(); got != !c.wantStandard {
			t.Errorf("env=%q setting=%q: relayEnabled() = %v, want %v", c.env, c.setting, got, !c.wantStandard)
		}
	}
}
