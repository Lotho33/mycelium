package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// Tests for the egress admin surface (egress.go): profile registration and
// selection, all offline — settings go to a throwaway config file, the trace
// endpoint is faked by swapping http.DefaultClient, and the wireproxy
// subprocess path is not exercised (it needs the wireproxy binary, which
// cannot be injected from this package).

// isolateEgressState points the settings file at a throwaway directory and
// drops any egress state an earlier test in the package may have left in
// memory, so each test sees an empty registry.
func isolateEgressState(t *testing.T) {
	t.Helper()
	prevBase := core.BasePath
	core.BasePath = t.TempDir()
	if err := os.MkdirAll(filepath.Join(core.BasePath, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	prevProfiles := managers.Settings.GetString("egress_profiles", "")
	managers.Settings.SetInMemory("egress_profiles", "")
	t.Cleanup(func() {
		core.BasePath = prevBase
		managers.Settings.SetInMemory("egress_profiles", prevProfiles)
	})
}

// egressAdminMux wires the egress routes on a fresh mux and installs the
// session signing key, so requests can carry a valid admin session cookie.
func egressAdminMux(t *testing.T) *http.ServeMux {
	t.Helper()
	SetAdminSessionKey([]byte("egress-test-master"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
	if !managers.Settings.IsSetupDone() {
		if err := managers.Settings.SaveInternal(map[string]any{"master_admin_hash": "test-admin-hash"}); err != nil {
			t.Fatalf("seed admin hash: %v", err)
		}
	}
	mux := http.NewServeMux()
	RegisterEgressRoutes(mux)
	return mux
}

// egressCall serves one authenticated request through the mux.
func egressCall(t *testing.T, mux *http.ServeMux, method, path, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
	}
	r.Header.Set("Accept", "application/json")
	r.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

// seedEgressProfiles writes a registry blob directly, for profiles the
// handler itself could not create (a wireproxy one, or a disabled one).
func seedEgressProfiles(t *testing.T, profiles ...managers.EgressProfile) {
	t.Helper()
	b, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	managers.Settings.SetInMemory("egress_profiles", string(b))
}

func decodeProfiles(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var out struct {
		Profiles []map[string]any `json:"profiles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out.Profiles
}

func findEgressRow(profiles []map[string]any, name string) (map[string]any, bool) {
	for _, p := range profiles {
		if p["name"] == name {
			return p, true
		}
	}
	return nil, false
}

// fakeTraceClient stands in for http.DefaultClient: the handler traces
// https://1.1.1.1/cdn-cgi/trace, and every such request gets the same canned
// trace body, so no test ever leaves the machine.
type fakeTraceClient struct {
	hits int
	urls []string
}

func (f *fakeTraceClient) RoundTrip(req *http.Request) (*http.Response, error) {
	f.hits++
	f.urls = append(f.urls, req.URL.String())
	body := "ip=203.0.113.7\nloc=IT\nwarp=off\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func useFakeTraceClient(t *testing.T) *fakeTraceClient {
	t.Helper()
	f := &fakeTraceClient{}
	prev := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: f}
	t.Cleanup(func() { http.DefaultClient = prev })
	return f
}

// Every egress route sits behind the admin session: API callers get 401,
// browsers get the login redirect, and a session cookie gets through.
func TestEgressRoutes_RequireAdminSession(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)

	routes := []struct{ method, path string }{
		{http.MethodGet, "/admin/egress"},
		{http.MethodPost, "/admin/egress"},
		{http.MethodPost, "/admin/egress/wireproxy"},
		{http.MethodPost, "/admin/egress/something/enabled"},
		{http.MethodPost, "/admin/egress/something/test"},
		{http.MethodDelete, "/admin/egress/something"},
		{http.MethodPost, "/admin/lua-plugins/egress/something"},
	}
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without session: status %d, want 401 (%s)", rt.method, rt.path, rec.Code, rec.Body.String())
		}

		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
			t.Errorf("%s %s without session: got %d Location %q, want 303 to /admin/login",
				rt.method, rt.path, rec.Code, rec.Header().Get("Location"))
		}
	}

	rec := egressCall(t, mux, http.MethodGet, "/admin/egress", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/egress with a session: status %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestListEgress_ProfilesAndWireproxyFields(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)
	seedEgressProfiles(t,
		managers.EgressProfile{Name: "alpha", Kind: "proxy", ProxyURL: "socks5://10.0.0.1:1080", Enabled: true},
		managers.EgressProfile{Name: "warp", Kind: "warp", ProxyURL: "socks5://127.0.0.1:2408", Enabled: false},
		managers.EgressProfile{Name: "wgbox", Kind: "wireproxy", ProxyURL: "socks5://127.0.0.1:1083", Enabled: true, Port: 1083},
	)

	rec := egressCall(t, mux, http.MethodGet, "/admin/egress", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d (%s)", rec.Code, rec.Body.String())
	}
	profiles := decodeProfiles(t, rec)

	// Built-in "direct" first, then the stored profiles sorted by name.
	var got []string
	for _, p := range profiles {
		got = append(got, p["name"].(string))
	}
	want := []string{"direct", "alpha", "warp", "wgbox"}
	if len(got) != len(want) {
		t.Fatalf("profile names = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("profile names = %v, want %v", got, want)
		}
	}

	direct, _ := findEgressRow(profiles, "direct")
	if direct["kind"] != "direct" || direct["enabled"] != true {
		t.Errorf("direct row = %v, want kind direct and enabled", direct)
	}
	alpha, _ := findEgressRow(profiles, "alpha")
	if alpha["enabled"] != true || alpha["proxy_url"] != "socks5://10.0.0.1:1080" {
		t.Errorf("alpha row = %v", alpha)
	}
	if _, hasPort := alpha["port"]; hasPort {
		t.Errorf("plain proxy row carries a port: %v", alpha)
	}
	warp, _ := findEgressRow(profiles, "warp")
	if warp["enabled"] != false {
		t.Errorf("warp row enabled = %v, want false", warp["enabled"])
	}
	// Only wireproxy rows expose port and the subprocess state (none runs here).
	wgbox, _ := findEgressRow(profiles, "wgbox")
	if wgbox["port"] != float64(1083) || wgbox["running"] != false {
		t.Errorf("wgbox row = %v, want port 1083 and running false", wgbox)
	}
}

func TestUpsertEgress_ValidationAndNormalization(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)

	for _, c := range []struct{ label, body string }{
		{"malformed JSON", `{"name":`},
		{"missing proxy_url", `{"name":"beta","kind":"proxy"}`},
		{"empty name", `{"name":"","kind":"proxy","proxy_url":"socks5://10.0.0.1:1080"}`},
		{"reserved name", `{"name":"direct","kind":"proxy","proxy_url":"socks5://10.0.0.1:1080"}`},
		{"bad kind", `{"name":"beta","kind":"bogus","proxy_url":"socks5://10.0.0.1:1080"}`},
	} {
		rec := egressCall(t, mux, http.MethodPost, "/admin/egress", "application/json", c.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%s)", c.label, rec.Code, rec.Body.String())
		}
	}

	// A valid upsert stores the profile enabled, with the name lower-cased
	// and the socks5 scheme added when the URL carries none.
	rec := egressCall(t, mux, http.MethodPost, "/admin/egress", "application/json",
		`{"name":"Beta","kind":"proxy","proxy_url":"10.0.0.9:1080"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid upsert: status %d (%s)", rec.Code, rec.Body.String())
	}
	stored := managers.EgressProfiles()
	p, ok := func() (managers.EgressProfile, bool) {
		for _, pr := range stored {
			if pr.Name == "beta" {
				return pr, true
			}
		}
		return managers.EgressProfile{}, false
	}()
	if !ok {
		t.Fatalf("profile beta not stored: %+v", stored)
	}
	if p.ProxyURL != "socks5://10.0.0.9:1080" || !p.Enabled || p.Kind != "proxy" {
		t.Errorf("stored beta = %+v, want socks5 URL, enabled, kind proxy", p)
	}

	// Upserting the same name replaces instead of duplicating.
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress", "application/json",
		`{"name":"beta","kind":"proxy","proxy_url":"socks5://10.0.0.9:1081"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-upsert: status %d (%s)", rec.Code, rec.Body.String())
	}
	count := 0
	for _, pr := range managers.EgressProfiles() {
		if pr.Name == "beta" {
			count++
			if pr.ProxyURL != "socks5://10.0.0.9:1081" {
				t.Errorf("re-upserted beta proxy_url = %q", pr.ProxyURL)
			}
		}
	}
	if count != 1 {
		t.Errorf("beta stored %d times, want 1", count)
	}
}

func TestSetEgressEnabled(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)
	if err := managers.UpsertEgressProfile(managers.EgressProfile{
		Name: "gamma", Kind: "proxy", ProxyURL: "socks5://10.0.0.2:1080", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Disabling makes the profile resolve as unavailable (fail closed).
	rec := egressCall(t, mux, http.MethodPost, "/admin/egress/gamma/enabled", "application/json", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable: status %d (%s)", rec.Code, rec.Body.String())
	}
	if p, ok := findEgressRow(decodeProfiles(t, rec), "gamma"); !ok || p["enabled"] != false {
		t.Errorf("gamma row after disable = %v", p)
	}
	if url, ok := managers.ResolveEgressProxy("gamma"); ok || url != "" {
		t.Errorf("disabled gamma resolved to (%q, %v), want (\"\", false)", url, ok)
	}

	// Re-enabling restores the proxy URL.
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress/gamma/enabled", "application/json", `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable: status %d (%s)", rec.Code, rec.Body.String())
	}
	if url, ok := managers.ResolveEgressProxy("gamma"); !ok || url != "socks5://10.0.0.2:1080" {
		t.Errorf("enabled gamma resolved to (%q, %v)", url, ok)
	}

	// Unknown profile → 404; malformed JSON → 400.
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress/ghost/enabled", "application/json", `{"enabled":true}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown profile: status %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress/gamma/enabled", "application/json", `{"enabled":`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: status %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func TestDeleteEgress(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)
	seedEgressProfiles(t,
		managers.EgressProfile{Name: "delta", Kind: "proxy", ProxyURL: "socks5://10.0.0.4:1080", Enabled: true},
		managers.EgressProfile{Name: "wg2", Kind: "wireproxy", ProxyURL: "socks5://127.0.0.1:1082", Enabled: true, Port: 1082},
	)

	// The built-in direct exit cannot go away.
	rec := egressCall(t, mux, http.MethodDelete, "/admin/egress/direct", "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "non si può eliminare") {
		t.Errorf("delete direct: status %d (%s)", rec.Code, rec.Body.String())
	}

	rec = egressCall(t, mux, http.MethodDelete, "/admin/egress/delta", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete delta: status %d (%s)", rec.Code, rec.Body.String())
	}
	if _, ok := findEgressRow(decodeProfiles(t, rec), "delta"); ok {
		t.Error("delta still listed after deletion")
	}

	// A wireproxy profile deletes too (no subprocess/conf in a test, so the
	// subprocess side is a no-op).
	rec = egressCall(t, mux, http.MethodDelete, "/admin/egress/wg2", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete wg2: status %d (%s)", rec.Code, rec.Body.String())
	}
	if _, ok := findEgressRow(decodeProfiles(t, rec), "wg2"); ok {
		t.Error("wg2 still listed after deletion")
	}

	// Deleting an unknown profile is not an error.
	if rec := egressCall(t, mux, http.MethodDelete, "/admin/egress/ghost", "", ""); rec.Code != http.StatusOK {
		t.Errorf("delete unknown: status %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestTestEgress_DirectTrace(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)
	f := useFakeTraceClient(t)

	rec := egressCall(t, mux, http.MethodPost, "/admin/egress/direct/test", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d (%s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if out["ok"] != true {
		t.Errorf("ok = %v, want true", out["ok"])
	}
	if out["exit_ip"] != "203.0.113.7" || out["exit_loc"] != "IT" || out["warp"] != "off" {
		t.Errorf("trace fields = %v", out)
	}
	if out["direct_ip"] != "203.0.113.7" {
		t.Errorf("direct_ip = %v, want the traced address", out["direct_ip"])
	}
	// Direct path: no proxy, so nothing can be leaking.
	if out["leaking"] != false {
		t.Errorf("leaking = %v, want false", out["leaking"])
	}
	// The handler traces twice (reference direct IP, then the profile) — and
	// only ever to the canned trace endpoint.
	if f.hits != 2 {
		t.Errorf("trace requests = %d, want 2", f.hits)
	}
	for _, u := range f.urls {
		if u != "https://1.1.1.1/cdn-cgi/trace" {
			t.Errorf("traced %q, want the trace endpoint", u)
		}
	}
}

func TestTestEgress_GuardsAndProxyFailure(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)
	useFakeTraceClient(t)

	// A disabled profile fails closed before any trace.
	seedEgressProfiles(t, managers.EgressProfile{
		Name: "off", Kind: "proxy", ProxyURL: "socks5://10.0.0.3:1080", Enabled: false,
	})
	rec := egressCall(t, mux, http.MethodPost, "/admin/egress/off/test", "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "uscita disabilitata") {
		t.Errorf("disabled profile: status %d (%s)", rec.Code, rec.Body.String())
	}

	// An enabled profile without a proxy URL is refused.
	seedEgressProfiles(t, managers.EgressProfile{Name: "noproxy", Kind: "proxy", ProxyURL: "", Enabled: true})
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress/noproxy/test", "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "uscita senza proxy configurato") {
		t.Errorf("proxy-less profile: status %d (%s)", rec.Code, rec.Body.String())
	}

	// A profile whose proxy rejects the tunnel gets 502 naming the egress.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		buf.WriteString("HTTP/1.1 502 CONNECT refused\r\n\r\n")
		conn.Close()
	}))
	t.Cleanup(srv.Close)

	if err := managers.UpsertEgressProfile(managers.EgressProfile{
		Name: "viaproxy", Kind: "proxy", ProxyURL: srv.URL, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	rec = egressCall(t, mux, http.MethodPost, "/admin/egress/viaproxy/test", "", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("proxy failure: status %d, want 502 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "la richiesta attraverso viaproxy") {
		t.Errorf("body %q does not name the failing egress", rec.Body.String())
	}
}

func multipartEgressForm(t *testing.T, name, confFile string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if name != "" {
		if err := mw.WriteField("name", name); err != nil {
			t.Fatal(err)
		}
	}
	if confFile != "" {
		fw, err := mw.CreateFormFile("conf", "wg.conf")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(confFile)); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

// Upload validation only: a successful upload starts a wireproxy subprocess,
// which this package cannot arrange (the binary path is fixed and external).
func TestUpsertWireproxyEgress_Validation(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)

	// A non-multipart body is rejected outright.
	req := httptest.NewRequest(http.MethodPost, "/admin/egress/wireproxy",
		strings.NewReader("name=wg&conf=whatever"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "form non valido") {
		t.Errorf("non-multipart body: status %d (%s)", rec.Code, rec.Body.String())
	}

	// Multipart without the conf file.
	body, ct := multipartEgressForm(t, "wg", "")
	rec = egressCallWithBody(t, mux, body, ct)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "file .conf mancante") {
		t.Errorf("missing conf: status %d (%s)", rec.Code, rec.Body.String())
	}

	// A name that sanitizes to nothing is refused before anything is stored.
	body, ct = multipartEgressForm(t, "!!!", "[Interface]\nPrivateKey = x\n")
	rec = egressCallWithBody(t, mux, body, ct)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nome egress non valido") {
		t.Errorf("unsanitizable name: status %d (%s)", rec.Code, rec.Body.String())
	}

	// A malformed WireGuard config is refused (and stores nothing).
	body, ct = multipartEgressForm(t, "wg-ok", "[Interface]\nAddress = 10.66.66.2/24\n")
	rec = egressCallWithBody(t, mux, body, ct)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "config non valida") {
		t.Errorf("malformed conf: status %d (%s)", rec.Code, rec.Body.String())
	}
	for _, p := range managers.EgressProfiles() {
		if p.Name == "wg-ok" {
			t.Error("wg-ok stored despite the rejected config")
		}
	}
}

// egressCallWithBody serves an authenticated multipart POST to the wireproxy
// endpoint from a pre-built body.
func egressCallWithBody(t *testing.T, mux *http.ServeMux, body *bytes.Buffer, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/egress/wireproxy", body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestSetPluginEgress(t *testing.T) {
	isolateEgressState(t)
	mux := egressAdminMux(t)

	const pluginID = "egrtest.flow"
	dir := t.TempDir()
	manifest := "id: " + pluginID + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte("function probe() return {} end"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() {
		engine.LuaPlugins.UnloadPlugin(pluginID)
		managers.Settings.SetInMemory("lua:"+pluginID+":global:"+engine.EgressSettingID, "")
	})

	setEgress := func(egress string) *httptest.ResponseRecorder {
		return egressCall(t, mux, http.MethodPost, "/admin/lua-plugins/egress/"+pluginID,
			"application/json", `{"egress":`+jsonQuote(egress)+`}`)
	}

	// Unknown plugin → 404.
	rec := egressCall(t, mux, http.MethodPost, "/admin/lua-plugins/egress/no.such.plugin",
		"application/json", `{"egress":"direct"}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "plugin non trovato") {
		t.Errorf("unknown plugin: status %d (%s)", rec.Code, rec.Body.String())
	}

	// Malformed JSON → 400.
	rec = egressCall(t, mux, http.MethodPost, "/admin/lua-plugins/egress/"+pluginID,
		"application/json", `{"egress":`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: status %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// Selecting the built-in direct exit persists and echoes back.
	rec = setEgress("direct")
	if rec.Code != http.StatusOK {
		t.Fatalf("select direct: status %d (%s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if out["egress"] != "direct" {
		t.Errorf("egress = %v, want direct", out["egress"])
	}
	if v := managers.Settings.GetString("lua:"+pluginID+":global:"+engine.EgressSettingID, ""); v != "direct" {
		t.Errorf("stored plugin egress = %q, want direct", v)
	}

	// A typo cannot silently reroute a plugin.
	rec = setEgress("nope")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "uscita sconosciuta: nope") {
		t.Errorf("unknown egress: status %d (%s)", rec.Code, rec.Body.String())
	}

	// A registered profile can be selected.
	if err := managers.UpsertEgressProfile(managers.EgressProfile{
		Name: "picked", Kind: "proxy", ProxyURL: "socks5://10.0.0.5:1080", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	rec = setEgress("picked")
	if rec.Code != http.StatusOK {
		t.Fatalf("select picked: status %d (%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if out["egress"] != "picked" {
		t.Errorf("egress = %v, want picked", out["egress"])
	}

	// An empty value clears the selection back to the manifest default.
	rec = setEgress("")
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: status %d (%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if out["egress"] != "direct" {
		t.Errorf("after clearing: egress = %v, want the manifest default direct", out["egress"])
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
