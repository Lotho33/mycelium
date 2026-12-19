package managers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Lotho33/stipes-sdk/sdk/gen"
)

func TestBrowserServiceConfigSettingOverridesEnv(t *testing.T) {
	withTempSettings(t)
	t.Setenv("MYCELIUM_BROWSER_URL", "http://env-host:8191")
	t.Setenv("MYCELIUM_BROWSER_API_KEY", "env-key")

	if u, k := BrowserServiceConfig(); u != "http://env-host:8191" || k != "env-key" {
		t.Fatalf("no setting: got %q,%q; want the environment", u, k)
	}

	if err := Settings.Save(map[string]any{BrowserURLSetting: " http://browser:8191 ", BrowserAPIKeySetting: "ui-key"}); err != nil {
		t.Fatal(err)
	}
	if u, k := BrowserServiceConfig(); u != "http://browser:8191" || k != "ui-key" {
		t.Fatalf("with setting: got %q,%q; want the dashboard values", u, k)
	}

	// Clearing the setting falls back to the environment again.
	if err := Settings.Save(map[string]any{BrowserURLSetting: "", BrowserAPIKeySetting: ""}); err != nil {
		t.Fatal(err)
	}
	if u, k := BrowserServiceConfig(); u != "http://env-host:8191" || k != "env-key" {
		t.Fatalf("cleared: got %q,%q; want the environment", u, k)
	}
}

func TestApplyBrowserServiceConfigConnectsAndDisconnects(t *testing.T) {
	withTempSettings(t)
	t.Setenv("MYCELIUM_BROWSER_URL", "")
	orig := BrowserClient()
	t.Cleanup(func() { SetBrowserClient(orig) })

	// Port 9 (discard): the background health check just logs a failure.
	if err := Settings.Save(map[string]any{BrowserURLSetting: "http://127.0.0.1:9/"}); err != nil {
		t.Fatal(err)
	}
	ApplyBrowserServiceConfig()
	if bc := BrowserClient(); bc == nil || bc.BaseURL() != "http://127.0.0.1:9" {
		t.Fatalf("after apply: client %+v, want one for http://127.0.0.1:9", bc)
	}

	if err := Settings.Save(map[string]any{BrowserURLSetting: ""}); err != nil {
		t.Fatal(err)
	}
	ApplyBrowserServiceConfig()
	if BrowserClient() != nil {
		t.Fatal("with no URL anywhere the client must be dropped")
	}
}

func TestWaitInterceptViaSendsRefererOnlyWhenSet(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		got = append(got, body)
		_, _ = w.Write([]byte(`{"intercepted_url":"https://cdn.example/master.m3u8","headers":{}}`))
	}))
	defer srv.Close()
	c := &BrowserServiceClient{baseURL: srv.URL, http: srv.Client()}
	req := &gen.WaitInterceptRequest{TriggerUrl: "https://embed.example/e/1", UrlPattern: "*playlist*", TimeoutMs: 1000}

	if _, err := c.WaitInterceptVia(context.Background(), req, "", "https://site.example/"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WaitInterceptVia(context.Background(), req, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d requests, want 2", len(got))
	}
	if got[0]["referer"] != "https://site.example/" {
		t.Fatalf("referer = %v, want it forwarded to /v1/sniff", got[0]["referer"])
	}
	if _, ok := got[1]["referer"]; ok {
		t.Fatalf("empty referer must not be sent, body %v", got[1])
	}
}

func TestHealthReportsNon2xxAsError(t *testing.T) {
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"engine":"chromium"}`))
	}))
	defer ready.Close()
	c := &BrowserServiceClient{baseURL: ready.URL, http: ready.Client()}
	isReady, engine, err := c.Health(context.Background())
	if err != nil {
		t.Fatalf("200 ready: unexpected error: %v", err)
	}
	if !isReady || engine != "chromium" {
		t.Fatalf("200 ready: got ready=%v engine=%q; want ready=true engine=chromium", isReady, engine)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"ready":false}`))
	}))
	defer down.Close()
	dc := &BrowserServiceClient{baseURL: down.URL, http: down.Client()}
	if _, _, err := dc.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("503: error = %v; want a non-nil error containing 503", err)
	}
}
