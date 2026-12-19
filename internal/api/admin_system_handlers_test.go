package api

// Tests for admin_system.go (system APIs). Everything runs through
// net/http/httptest against the real handler functions: no external network,
// no Redis, no database. Every global touched (settings memory, core.BasePath,
// the browser client, the cached upstream client, the latest-version cache,
// the segment cache, environment variables) is restored with t.Cleanup /
// t.Setenv, so the suite is safe under -count=3 and without t.Parallel.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// sysSettingsReset gives the test a pristine settings state: a throwaway
// config file (holding only the admin hash, so sessions stay valid and
// IsSetupDone() is true) is reloaded into memory, and cleanup restores the
// original core.BasePath and reloads settings from it. In-memory SetInMemory
// leftovers from earlier tests are dropped along with the reload — every
// test seeds what it asserts on, so a clean slate is the right baseline.
// It returns the throwaway BasePath for tests that also need to write files
// (e.g. the dashboard template).
func sysSettingsReset(t *testing.T) string {
	t.Helper()
	prevBase := core.BasePath
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
		t.Fatalf("mkdir temp data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data", "config.json"),
		[]byte(`{"master_admin_hash":"test-admin-hash"}`), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	core.BasePath = dir
	managers.Settings.Load()
	t.Cleanup(func() {
		core.BasePath = prevBase
		managers.Settings.Load()
	})
	return dir
}

// sysNoBrowserClient forces the process-wide browser client to nil for the
// test's duration and restores whatever was there before.
func sysNoBrowserClient(t *testing.T) {
	t.Helper()
	prev := managers.BrowserClient()
	managers.SetBrowserClient(nil)
	t.Cleanup(func() { managers.SetBrowserClient(prev) })
}

// sysInfo calls getAdminInfo and decodes the body into a generic map. The
// latest-version cache is pinned to "" (not yet fetched) for determinism;
// the value found at entry is restored with t.Cleanup, so the global is
// left exactly as it was.
func sysInfo(t *testing.T) map[string]any {
	t.Helper()
	prev := core.LatestVersion()
	core.SetLatestVersionForTest("")
	t.Cleanup(func() { core.SetLatestVersionForTest(prev) })
	rec := httptest.NewRecorder()
	getAdminInfo(rec, httptest.NewRequest(http.MethodGet, "/admin/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode /admin/info: %v (body=%s)", err, rec.Body.String())
	}
	return d
}

// sysPluginEntry calls getPluginsInfo and returns the entry for id.
func sysPluginEntry(t *testing.T, id string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	getPluginsInfo(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var all map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatalf("decode /admin/plugins/info: %v", err)
	}
	p, ok := all[id]
	if !ok {
		t.Fatalf("plugin %q missing from response (have: %v)", id, len(all))
	}
	return p
}

// loadSysPlugin drops a manifest.yaml + init.lua into a temp dir and loads it
// into the process-wide Lua plugin manager (the same pattern the package's
// other plugin tests use). UnloadPlugin at cleanup quiesces the hot-reload
// watcher and task/warmup goroutines loadPlugin started.
func loadSysPlugin(t *testing.T, id, manifest, initLua string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(initLua), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin %s: %v", id, err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
}

const sysPluginManifest = `id: sysinfo.test
name: SysInfo
version: 1.4.2
description: plugin di prova
direct_egress: true
pool_size: 1
entrypoints:
  probe: probe
settings:
  global:
    - id: api_key
      label: Chiave API
      type: password
      required: true
    - id: base_url
      label: Base URL
      type: string
      default: http://default.invalid
tasks:
  - function: refresh
    cron: "@every 1h"
exposes:
  capabilities:
    - catalog
  catalogs:
    - id: main
      name: Main
      type: movie
`

// ── POST /admin/settings/save ───────────────────────────────────────────────

func TestSaveSettings_RejectsMalformedBody(t *testing.T) {
	sysSettingsReset(t)
	rec := httptest.NewRecorder()
	saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"server_port": not-json`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Body non valido") {
		t.Fatalf("status %d body %s; want 400 Body non valido", rec.Code, rec.Body.String())
	}
}

func TestSaveSettings_RejectsDisallowedKey(t *testing.T) {
	sysSettingsReset(t)
	origIPv6 := core.EgressPreferIPv6()
	t.Cleanup(func() { core.SetEgressPreferIPv6(origIPv6) })

	// The allowlist rejects the whole payload: not even the allowed keys
	// (egress_ipv6) may be stored or applied. saveSettings answers a
	// disallowed key with 500 "Errore salvataggio": that is a suspected bug
	// (invalid input should be a 400, like the malformed-body case above),
	// so the test deliberately does not pin that status code — it only
	// asserts that the payload was rejected.
	rec := httptest.NewRecorder()
	saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"evil_key":"1","egress_ipv6":"1"}`)))
	if rec.Code < http.StatusBadRequest {
		t.Fatalf("status %d; want the payload rejected with 4xx/5xx", rec.Code)
	}
	if managers.Settings.GetString("egress_ipv6", "") != "" {
		t.Error("disallowed payload stored egress_ipv6 anyway")
	}
	if core.EgressPreferIPv6() != origIPv6 {
		t.Error("disallowed payload applied the egress_ipv6 side effect anyway")
	}
}

func TestSaveSettings_BrowserURLValidation(t *testing.T) {
	sysSettingsReset(t)
	sysNoBrowserClient(t)

	for _, bad := range []string{"ftp://browser:8191", "http://", "browser:8191", "://x", "nota un URL"} {
		rec := httptest.NewRecorder()
		saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
			strings.NewReader(`{"browser_service_url":`+jsonQuote(bad)+`}`)))
		if rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), "indirizzo del servizio browser non valido") {
			t.Errorf("URL %q: status %d body %s; want 400 invalid-browser-url",
				bad, rec.Code, rec.Body.String())
		}
	}
	if managers.Settings.GetString(managers.BrowserURLSetting, "") != "" {
		t.Error("a rejected browser URL was still stored")
	}
}

func TestSaveSettings_ValidBrowserURLReconnects(t *testing.T) {
	sysSettingsReset(t)
	prev := managers.BrowserClient()
	t.Cleanup(func() { managers.SetBrowserClient(prev) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"engine":"test"}`))
	}))
	t.Cleanup(srv.Close)

	rec := httptest.NewRecorder()
	saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"browser_service_url":`+jsonQuote(srv.URL)+`}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s; want 200", rec.Code, rec.Body.String())
	}
	if got := managers.Settings.GetString(managers.BrowserURLSetting, ""); got != srv.URL {
		t.Errorf("stored browser_service_url = %q; want %q", got, srv.URL)
	}
	bc := managers.BrowserClient()
	if bc == nil || bc.BaseURL() != srv.URL {
		t.Fatalf("browser client = %v; want a client pointed at %s", bc, srv.URL)
	}
}

// A key-only change reconnects the client from the full config; with no URL
// anywhere (setting empty, env empty) that means dropping the client.
func TestSaveSettings_BrowserKeyChangeDropsUnconfiguredClient(t *testing.T) {
	sysSettingsReset(t)
	sysNoBrowserClient(t)
	t.Setenv("MYCELIUM_BROWSER_URL", "")
	t.Setenv("MYCELIUM_BROWSER_API_KEY", "")

	rec := httptest.NewRecorder()
	saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"browser_service_api_key":"nuova-chiave"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s; want 200", rec.Code, rec.Body.String())
	}
	if managers.BrowserClient() != nil {
		t.Fatal("key-only change with no URL anywhere must leave the client nil")
	}
	if got := managers.Settings.GetString(managers.BrowserAPIKeySetting, ""); got != "nuova-chiave" {
		t.Errorf("stored browser_service_api_key = %q; want %q", got, "nuova-chiave")
	}
}

func TestSaveSettings_HttpProfileResetsUpstreamClients(t *testing.T) {
	sysSettingsReset(t)
	prevClient := managers.BrowserClient()
	t.Cleanup(func() { managers.SetBrowserClient(prevClient) })
	managers.SetBrowserClient(nil) // direct-path transport construction only

	upstreamMu.Lock()
	prevSession := proxySession
	upstreamMu.Unlock()
	t.Cleanup(func() {
		upstreamMu.Lock()
		proxySession = prevSession
		upstreamMu.Unlock()
	})

	if getProxySession() == nil {
		t.Fatal("precondition: getProxySession must build a client")
	}

	rec := httptest.NewRecorder()
	saveSettings(rec, httptest.NewRequest(http.MethodPost, "/admin/settings/save",
		strings.NewReader(`{"http_profile":"standard"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s; want 200", rec.Code, rec.Body.String())
	}
	upstreamMu.Lock()
	dropped := proxySession == nil
	upstreamMu.Unlock()
	if !dropped {
		t.Fatal("saving http_profile must drop the cached upstream clients")
	}
}

// ── system endpoints ────────────────────────────────────────────────────────

func TestSettingNumber(t *testing.T) {
	sysSettingsReset(t)
	const key = "sys_number_test"
	for _, c := range []struct {
		set  string
		want float64
	}{
		{"", 4.2}, // unset → default
		{"3.5", 3.5},
		{" 7 ", 7},   // trimmed
		{"abc", 4.2}, // not a number → default
		{"-2", 4.2},  // negative → default
		{"0", 0},     // zero is a valid value
	} {
		managers.Settings.SetInMemory(key, c.set)
		if got := settingNumber(key, 4.2); got != c.want {
			t.Errorf("settingNumber(%q=%q) = %v; want %v", key, c.set, got, c.want)
		}
	}
}

func TestGetCoreResources(t *testing.T) {
	rec := httptest.NewRecorder()
	getCoreResources(rec, httptest.NewRequest(http.MethodGet, "/admin/core/resources", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q; want application/json", ct)
	}
	var d struct {
		PID        int     `json:"pid"`
		MemBytes   int64   `json:"mem_bytes"`
		CPUPercent float64 `json:"cpu_percent"`
		UptimeSec  int64   `json:"uptime_sec"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, rec.Body.String())
	}
	if d.PID != os.Getpid() {
		t.Errorf("pid = %d; want %d", d.PID, os.Getpid())
	}
	if d.MemBytes <= 0 {
		t.Errorf("mem_bytes = %d; want > 0", d.MemBytes)
	}
	if d.CPUPercent < 0 || d.UptimeSec < 0 {
		t.Errorf("cpu_percent = %v, uptime_sec = %d; want >= 0", d.CPUPercent, d.UptimeSec)
	}
}

func TestGetWarmStats(t *testing.T) {
	rec := httptest.NewRecorder()
	getWarmStats(rec, httptest.NewRequest(http.MethodGet, "/admin/warm-stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, rec.Body.String())
	}
	// Values are process-wide counters: only the shape is asserted.
	for _, k := range []string{
		"warm_started", "warm_joined", "warm_skipped", "warm_completed_ok",
		"warm_completed_err", "warm_hit", "warm_hit_inflight", "warm_duration",
		"resolve_duration_fresh", "resolve_duration_joined",
	} {
		if _, ok := d[k]; !ok {
			t.Errorf("missing key %q", k)
		}
	}
}

func TestClearCacheHandler(t *testing.T) {
	// clearCacheHandler wipes the process-wide segment cache, and segCache
	// offers no way to enumerate pre-existing entries, so the test follows
	// the package's cache-test convention: start from a clean cache and
	// restore that same clean baseline on cleanup.
	managers.Segments.Reset()
	t.Cleanup(managers.Segments.Reset)
	managers.Segments.Put("http://cache.test/a.ts", []byte("aaa"))
	managers.Segments.Put("http://cache.test/b.ts", []byte("bbb"))
	if managers.Segments.Len() == 0 {
		t.Fatal("precondition: the segment cache must hold the seeded entries")
	}

	rec := httptest.NewRecorder()
	clearCacheHandler(rec, httptest.NewRequest(http.MethodPost, "/admin/cache/clear", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var d map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d["status"] != "ok" {
		t.Fatalf("body = %s; want {\"status\":\"ok\"}", rec.Body.String())
	}
	if managers.Segments.Len() != 0 || managers.Segments.ByteLen() != 0 {
		t.Errorf("cache not emptied: len=%d bytes=%d", managers.Segments.Len(), managers.Segments.ByteLen())
	}
}

func TestCoreUpdate_GitHubLatestUnavailable(t *testing.T) {
	// "" = latest release not fetched yet; restore the previous value so the
	// global cache is left as it was found.
	prev := core.LatestVersion()
	core.SetLatestVersionForTest("")
	t.Cleanup(func() { core.SetLatestVersionForTest(prev) })
	rec := httptest.NewRecorder()
	coreUpdate(rec, httptest.NewRequest(http.MethodPost, "/admin/core/update", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d; want 503 (body=%s)", rec.Code, rec.Body.String())
	}
	var d map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(d["detail"], "versione GitHub non ancora disponibile") {
		t.Errorf("detail = %q; want the not-yet-available message", d["detail"])
	}
}

// ── GET /admin/info ─────────────────────────────────────────────────────────

type sysAdminInfo struct {
	UptimeSeconds   int64  `json:"uptime_seconds"`
	Version         string `json:"version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	StartTime       string `json:"start_time"`
	ServerHost      string `json:"server_host"`
	ServerHostEnv   bool   `json:"server_host_env"`
	InDocker        bool   `json:"in_docker"`
	EgressIPv6      bool   `json:"egress_ipv6"`
}

func TestGetAdminInfo_ServerHostDockerFlags(t *testing.T) {
	sysSettingsReset(t)
	t.Setenv("MYCELIUM_SERVER_HOST", "")
	t.Setenv("MYCELIUM_DOCKER", "")

	d := sysInfo(t)
	var info sysAdminInfo
	raw, _ := json.Marshal(d)
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decode subset: %v", err)
	}
	if info.Version != core.Version {
		t.Errorf("version = %q; want %q", info.Version, core.Version)
	}
	if info.LatestVersion != "" || info.UpdateAvailable {
		t.Errorf("latest = %q update = %v; want empty/false", info.LatestVersion, info.UpdateAvailable)
	}
	if _, err := time.Parse(time.RFC3339, info.StartTime); err != nil {
		t.Errorf("start_time %q is not RFC3339: %v", info.StartTime, err)
	}
	if info.UptimeSeconds < 0 {
		t.Errorf("uptime_seconds = %d; want >= 0", info.UptimeSeconds)
	}
	if info.ServerHost != "" || info.ServerHostEnv {
		t.Errorf("server_host = %q env = %v; want empty/false", info.ServerHost, info.ServerHostEnv)
	}
	if info.InDocker {
		t.Error("in_docker true without MYCELIUM_DOCKER=1")
	}
	if info.EgressIPv6 != core.EgressPreferIPv6() {
		t.Errorf("egress_ipv6 = %v; want %v", info.EgressIPv6, core.EgressPreferIPv6())
	}

	t.Setenv("MYCELIUM_SERVER_HOST", "box.example")
	info.ServerHost, info.ServerHostEnv = "", false
	raw, _ = json.Marshal(sysInfo(t))
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if info.ServerHost != "box.example" || !info.ServerHostEnv {
		t.Errorf("server_host = %q env = %v; want box.example/true", info.ServerHost, info.ServerHostEnv)
	}

	// The setting wins over the environment, which is still reported.
	managers.Settings.SetInMemory("server_host", "from-setting")
	raw, _ = json.Marshal(sysInfo(t))
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if info.ServerHost != "from-setting" || !info.ServerHostEnv {
		t.Errorf("server_host = %q env = %v; want from-setting/true", info.ServerHost, info.ServerHostEnv)
	}

	t.Setenv("MYCELIUM_DOCKER", "1")
	raw, _ = json.Marshal(sysInfo(t))
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if !info.InDocker {
		t.Error("in_docker false with MYCELIUM_DOCKER=1")
	}
}

func TestGetAdminInfo_BrowserServiceFields(t *testing.T) {
	sysSettingsReset(t)
	sysNoBrowserClient(t)
	t.Setenv("MYCELIUM_BROWSER_URL", "")
	t.Setenv("MYCELIUM_BROWSER_API_KEY", "")
	t.Setenv("MYCELIUM_HTTP_PROFILE", "")

	strField := func(d map[string]any, k string) string {
		t.Helper()
		v, _ := d[k].(string)
		return v
	}
	boolField := func(d map[string]any, k string) bool {
		t.Helper()
		v, _ := d[k].(bool)
		return v
	}

	d := sysInfo(t)
	if strField(d, "browser_service_url") != "" || strField(d, "browser_service_url_env") != "" {
		t.Errorf("browser URL fields not empty: %q / %q",
			strField(d, "browser_service_url"), strField(d, "browser_service_url_env"))
	}
	if boolField(d, "browser_service_key_set") || boolField(d, "browser_service_key_env_set") {
		t.Error("browser key flags true with nothing set")
	}
	if boolField(d, "browser_service_active") || strField(d, "http_profile") != "direct" {
		t.Errorf("active = %v profile = %q; want false/direct",
			boolField(d, "browser_service_active"), strField(d, "http_profile"))
	}
	if _, ok := d["browser_service_api_key"]; ok {
		t.Error("the browser API key must never be sent back to the dashboard")
	}

	managers.Settings.SetInMemory(managers.BrowserURLSetting, "http://svc:8191")
	managers.Settings.SetInMemory(managers.BrowserAPIKeySetting, "k")
	t.Setenv("MYCELIUM_BROWSER_URL", "http://envsvc:1")
	t.Setenv("MYCELIUM_BROWSER_API_KEY", "ek")
	d = sysInfo(t)
	if strField(d, "browser_service_url") != "http://svc:8191" ||
		strField(d, "browser_service_url_env") != "http://envsvc:1" ||
		!boolField(d, "browser_service_key_set") || !boolField(d, "browser_service_key_env_set") {
		t.Errorf("browser fields: url=%q env=%q key_set=%v key_env=%v",
			strField(d, "browser_service_url"), strField(d, "browser_service_url_env"),
			boolField(d, "browser_service_key_set"), boolField(d, "browser_service_key_env_set"))
	}

	// A configured client → active, and the upstream path flips to browser-relay;
	// MYCELIUM_HTTP_PROFILE=standard still forces "standard".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"engine":"test"}`))
	}))
	t.Cleanup(srv.Close)
	if err := managers.ConnectBrowserClient(srv.URL, ""); err != nil {
		t.Fatalf("ConnectBrowserClient: %v", err)
	}
	d = sysInfo(t)
	if !boolField(d, "browser_service_active") || strField(d, "http_profile") != "browser-relay" {
		t.Errorf("active = %v profile = %q; want true/browser-relay",
			boolField(d, "browser_service_active"), strField(d, "http_profile"))
	}
	t.Setenv("MYCELIUM_HTTP_PROFILE", "standard")
	if got := strField(sysInfo(t), "http_profile"); got != "standard" {
		t.Errorf("http_profile = %q; want standard", got)
	}
}

type sysDownloadInfo struct {
	Enabled         bool    `json:"download_enabled"`
	QuotaGB         float64 `json:"download_quota_gb"`
	MinFreeGB       float64 `json:"download_min_free_gb"`
	RetentionDays   float64 `json:"download_retention_days"`
	MaxMbps         float64 `json:"download_max_mbps"`
	Pace            float64 `json:"download_pace"`
	PauseStreaming  bool    `json:"download_pause_while_streaming"`
	DeleteAfterFetc bool    `json:"download_delete_after_fetch"`
	WarmEnabled     bool    `json:"warm_resolve_enabled"`
	WarmPerHour     float64 `json:"warm_resolve_per_hour"`
}

func TestGetAdminInfo_DownloadAndWarmDefaults(t *testing.T) {
	sysSettingsReset(t)

	decode := func(d map[string]any) sysDownloadInfo {
		raw, _ := json.Marshal(d)
		var out sysDownloadInfo
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode subset: %v", err)
		}
		return out
	}

	info := decode(sysInfo(t))
	if !info.Enabled || info.QuotaGB != 20 || info.MinFreeGB != 3 || info.RetentionDays != 7 ||
		info.MaxMbps != 0 || info.Pace != 2 || !info.PauseStreaming || info.DeleteAfterFetc ||
		!info.WarmEnabled || info.WarmPerHour != 20 {
		t.Errorf("defaults wrong: %+v", info)
	}
	// No installed web build in the throwaway BasePath.
	d := sysInfo(t)
	if v, _ := d["pileus_web_version"].(string); v != "" {
		t.Errorf("pileus_web_version = %q; want empty", v)
	}
	if v, _ := d["pileus_web_build"].(string); v != "" {
		t.Errorf("pileus_web_build = %q; want empty", v)
	}

	managers.Settings.SetInMemory("download_enabled", "0")
	managers.Settings.SetInMemory("download_quota_gb", "50")
	managers.Settings.SetInMemory("download_pace", "-1") // negative → default
	managers.Settings.SetInMemory("download_delete_after_fetch", "1")
	managers.Settings.SetInMemory("warm_resolve_enabled", "false")
	managers.Settings.SetInMemory("warm_resolve_per_hour", "5.5")
	info = decode(sysInfo(t))
	if info.Enabled || info.QuotaGB != 50 || info.Pace != 2 || !info.DeleteAfterFetc ||
		info.WarmEnabled || info.WarmPerHour != 5.5 {
		t.Errorf("overrides wrong: %+v", info)
	}
}

func TestGetAdminInfo_PileusWebRepoAndHold(t *testing.T) {
	sysSettingsReset(t)

	strField := func(d map[string]any, k string) string {
		t.Helper()
		v, _ := d[k].(string)
		return v
	}
	boolField := func(d map[string]any, k string) bool {
		t.Helper()
		v, _ := d[k].(bool)
		return v
	}

	d := sysInfo(t)
	if strField(d, "pileus_web_repo") != defaultPileusWebRepo || !boolField(d, "pileus_web_auto_update") {
		t.Errorf("repo = %q auto = %v; want %q/true",
			strField(d, "pileus_web_repo"), boolField(d, "pileus_web_auto_update"), defaultPileusWebRepo)
	}
	if strField(d, "pileus_web_held") != "" {
		t.Errorf("held = %q; want empty", strField(d, "pileus_web_held"))
	}

	managers.Settings.SetInMemory("pileus_web_repo", "acme/web")
	if got := strField(sysInfo(t), "pileus_web_repo"); got != "acme/web" {
		t.Errorf("pileus_web_repo = %q; want acme/web", got)
	}
	// The held tag is "<repo>@<tag>": only the part after the last "@" counts.
	for tag, want := range map[string]string{
		"acme/web@v9.9.9": "v9.9.9",
		"senza-chioccola": "",
		"a@b@v1.2.3":      "v1.2.3",
	} {
		managers.Settings.SetInMemory(pileusWebHoldTagKey, tag)
		if got := strField(sysInfo(t), "pileus_web_held"); got != want {
			t.Errorf("held(%q) = %q; want %q", tag, got, want)
		}
	}
	managers.Settings.SetInMemory("pileus_web_auto_update", "0")
	if boolField(sysInfo(t), "pileus_web_auto_update") {
		t.Error("pileus_web_auto_update true after setting 0")
	}
}

// ── GET /admin/plugins/info ─────────────────────────────────────────────────

func TestGetPluginsInfo_SystemPluginLifecycle(t *testing.T) {
	// The lifecycle flags live in the process-wide settings: start from a
	// clean baseline and put back the original value of every key the test
	// touches, not a hardcoded "".
	const apiKeyKey = "lua:sysinfo.test:global:api_key"
	const disabledKey = "plugin_sysinfo.test_disabled"
	prevAPIKey := managers.Settings.GetString(apiKeyKey, "")
	prevDisabled := managers.Settings.GetString(disabledKey, "")
	t.Cleanup(func() {
		managers.Settings.SetInMemory(apiKeyKey, prevAPIKey)
		managers.Settings.SetInMemory(disabledKey, prevDisabled)
	})
	sysSettingsReset(t)
	loadSysPlugin(t, "sysinfo.test", sysPluginManifest, "function probe() return {} end")

	// Phase 1 — required password unset: waiting / not_configured. The password
	// field reports no value at all (IsSet false is omitted, CurrentValue too).
	p := sysPluginEntry(t, "sysinfo.test")
	if p["plugin_name"] != "SysInfo" || p["plugin_type"] != "lua" ||
		p["description"] != "plugin di prova" || p["version"] != "1.4.2" {
		t.Errorf("static fields wrong: %v", p)
	}
	if p["status"] != "not_configured" || p["run_state"] != "waiting" || p["is_active"] != false {
		t.Errorf("lifecycle: status=%v state=%v active=%v; want not_configured/waiting/false",
			p["status"], p["run_state"], p["is_active"])
	}
	if mr, ok := p["missing_required"].([]any); !ok || len(mr) != 1 || mr[0] != "api_key" {
		t.Errorf("missing_required = %v; want [api_key]", p["missing_required"])
	}
	if p["ready"] != true || p["process"] != true ||
		p["catalogs_total"] != float64(1) || p["catalogs_enabled"] != float64(1) {
		t.Errorf("ready/process/catalogs wrong: %v", p)
	}
	if caps, ok := p["capabilities"].([]any); !ok || len(caps) != 1 || caps[0] != "catalog" {
		t.Errorf("capabilities = %v; want [catalog]", p["capabilities"])
	}
	if p["egress"] != "direct" {
		t.Errorf("egress = %v; want direct (direct_egress manifest)", p["egress"])
	}
	if p["discarded_states"] != float64(0) {
		t.Errorf("discarded_states = %v; want 0", p["discarded_states"])
	}
	if rs, ok := p["runtime_status"].(map[string]any); !ok || rs["label"] != engine.StatusReady {
		t.Errorf("runtime_status = %v; want label ready", p["runtime_status"])
	}
	if tasks, ok := p["tasks"].([]any); !ok || len(tasks) != 1 {
		t.Fatalf("tasks = %v; want one entry", p["tasks"])
	} else if task, ok := tasks[0].(map[string]any); !ok || task["function"] != "refresh" || task["cron"] != "@every 1h" {
		t.Errorf("task = %v; want refresh/@every 1h", tasks[0])
	}
	fields, ok := p["fields"].([]any)
	if !ok || len(fields) != 2 {
		t.Fatalf("fields = %v; want two entries", p["fields"])
	}
	f0, _ := fields[0].(map[string]any)
	f1, _ := fields[1].(map[string]any)
	if f0["key"] != "api_key" || f0["type"] != "password" || f0["required"] != true {
		t.Errorf("api_key field = %v", f0)
	}
	if _, has := f0["current_value"]; has {
		t.Error("password field leaked its value via current_value")
	}
	if _, has := f0["is_set"]; has {
		t.Error("password field reported is_set while unset (false must be omitted)")
	}
	if f1["key"] != "base_url" || f1["type"] != "string" || f1["current_value"] != "http://default.invalid" {
		t.Errorf("base_url field = %v; want current_value http://default.invalid", f1)
	}

	// Phase 2 — required key stored: stopped / disabled, password reported as
	// set but its value never leaves the server.
	managers.Settings.SetInMemory("lua:sysinfo.test:global:api_key", "secret")
	p = sysPluginEntry(t, "sysinfo.test")
	if p["run_state"] != "stopped" || p["status"] != "disabled" || p["is_active"] != false {
		t.Errorf("lifecycle: state=%v status=%v active=%v; want stopped/disabled/false",
			p["run_state"], p["status"], p["is_active"])
	}
	if mr, ok := p["missing_required"].([]any); ok && len(mr) != 0 {
		t.Errorf("missing_required = %v; want empty", p["missing_required"])
	}
	fields, _ = p["fields"].([]any)
	f0, _ = fields[0].(map[string]any)
	if f0["is_set"] != true {
		t.Errorf("api_key is_set = %v; want true", f0["is_set"])
	}
	if _, has := f0["current_value"]; has {
		t.Error("password field leaked its value after being set")
	}

	// Phase 3 — explicitly enabled: running / ok. With a scheduled task and no
	// successful run yet, the fallback runtime status is "syncing".
	managers.Settings.SetInMemory("plugin_sysinfo.test_disabled", "false")
	p = sysPluginEntry(t, "sysinfo.test")
	if p["run_state"] != "running" || p["status"] != "ok" || p["is_active"] != true {
		t.Errorf("lifecycle: state=%v status=%v active=%v; want running/ok/true",
			p["run_state"], p["status"], p["is_active"])
	}
	if rs, ok := p["runtime_status"].(map[string]any); !ok || rs["label"] != engine.StatusSyncing ||
		rs["detail"] != "Prima indicizzazione in corso…" {
		t.Errorf("runtime_status = %v; want syncing/Prima indicizzazione in corso…", p["runtime_status"])
	}

	// An unknown id is never invented.
	rec := httptest.NewRecorder()
	getPluginsInfo(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/info", nil))
	var all map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if _, ok := all["sysinfo.nope"]; ok {
		t.Error("unknown plugin id appeared in the response")
	}
}

// ── GET /admin/browser-service/health ───────────────────────────────────────

func TestBrowserServiceHealth_NoClient(t *testing.T) {
	sysNoBrowserClient(t)
	rec := httptest.NewRecorder()
	browserServiceHealth(rec, httptest.NewRequest(http.MethodGet, "/admin/browser-service/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", rec.Code)
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d["configured"] != false {
		t.Errorf("configured = %v; want false", d["configured"])
	}
}

func TestBrowserServiceHealth_ReadyService(t *testing.T) {
	prev := managers.BrowserClient()
	t.Cleanup(func() { managers.SetBrowserClient(prev) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"engine":"chromium-test"}`))
	}))
	t.Cleanup(srv.Close)
	if err := managers.ConnectBrowserClient(srv.URL, "k-123"); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	browserServiceHealth(rec, httptest.NewRequest(http.MethodGet, "/admin/browser-service/health", nil))
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d["configured"] != true || d["ready"] != true || d["engine"] != "chromium-test" {
		t.Errorf("response = %v; want configured/ready/chromium-test", d)
	}
	if _, hasErr := d["error"]; hasErr {
		t.Error("unexpected error field on a healthy service")
	}
}

func TestBrowserServiceHealth_UnreachableService(t *testing.T) {
	prev := managers.BrowserClient()
	t.Cleanup(func() { managers.SetBrowserClient(prev) })
	// The service answers nothing: the server stays up — so the port is
	// definitely ours, with no race on a released port — but the handler
	// drops the connection without writing any response.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return // an empty 200 would still fail the health decode
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	if err := managers.ConnectBrowserClient(srv.URL, ""); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	browserServiceHealth(rec, httptest.NewRequest(http.MethodGet, "/admin/browser-service/health", nil))
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d["configured"] != true || d["ready"] != false {
		t.Errorf("response = %v; want configured true, ready false", d)
	}
	// RedactURLError keeps the operation and the host, so the error names
	// the service address, e.g. `Get 127.0.0.1:PORT: EOF`.
	errStr, ok := d["error"].(string)
	if !ok || !strings.Contains(errStr, "127.0.0.1") {
		t.Errorf("error = %v; want a transport error naming the service host (127.0.0.1)", d["error"])
	}
}

// Known bug: Health() ignores HTTP status codes — a 500 whose body is valid
// JSON decodes with err=nil, so a failing browser service is reported as
// configured/ready=false with no "error" field, indistinguishable from a
// healthy-but-not-ready one. This test asserts the DESIRED behaviour (the 500
// must surface as an error) and stays skipped until the bug is fixed; only
// transport errors currently produce out["error"] (see
// TestBrowserServiceHealth_UnreachableService).
func TestBrowserServiceHealth_ErrorStatusIsReportedAsError(t *testing.T) {
	t.Skip("bug noto: Health() ignora il codice di stato HTTP — un 500 del servizio browser non produce il campo error")

	prev := managers.BrowserClient()
	t.Cleanup(func() { managers.SetBrowserClient(prev) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json") // headers before WriteHeader, or they are ignored
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"ready":false,"engine":"x"}`))
	}))
	t.Cleanup(srv.Close)
	if err := managers.ConnectBrowserClient(srv.URL, ""); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	browserServiceHealth(rec, httptest.NewRequest(http.MethodGet, "/admin/browser-service/health", nil))
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d["configured"] != true || d["ready"] != false {
		t.Errorf("response = %v; want configured true, ready false", d)
	}
	if _, hasErr := d["error"]; !hasErr {
		t.Error("a 500 from the browser service must be reported with an error field")
	}
}
