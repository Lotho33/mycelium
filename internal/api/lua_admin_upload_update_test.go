package api

import (
	"archive/zip"
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/engine"
)

// buildZipBytes is buildZip (zip_extract_test.go) minus the *zip.Reader
// wrapping — uploadLuaPlugin needs raw bytes to put in a multipart body.
func buildZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %q: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func postLuaPluginZip(t *testing.T, filename string, zipBytes []byte) *httptest.ResponseRecorder {
	t.Helper()
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	part, err := mw.CreateFormFile("plugin_file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(zipBytes); err != nil {
		t.Fatalf("write zip into form: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/lua-plugins/upload", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	uploadLuaPlugin(rec, req)
	return rec
}

// A ZIP whose file name differs from the installed plugin's directory
// updates that plugin, keyed on the id in manifest.yaml. A runtime file the
// ZIP doesn't carry survives; a file present in both is replaced.
func TestUploadLuaPlugin_UpdatesExistingPluginByManifestID(t *testing.T) {
	tmp := t.TempDir()
	oldBase := core.BasePath
	core.BasePath = tmp
	t.Cleanup(func() { core.BasePath = oldBase })

	pluginsDir := core.AppPath("plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}

	// An existing installation (the directory name is incidental: the update
	// keys off manifest.yaml).
	const id = "testplug"
	installDir := filepath.Join(pluginsDir, id)
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatalf("mkdir install dir: %v", err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(installDir, rel), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("manifest.yaml", manifest)
	write("init.lua", "function probe() return {v=1} end")
	write("runtime_cache.json", `{"stale":false}`) // stands in for catalog_cache.json etc.

	if err := engine.LuaPlugins.LoadPlugin(installDir); err != nil {
		t.Fatalf("initial LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })

	// "Update" ZIP: deliberately named nothing like the plugin id or its
	// install directory — this is exactly the scenario the old
	// filename-derived destDir got wrong. Contains a changed init.lua and
	// NOT runtime_cache.json.
	updateZip := buildZipBytes(t, map[string]string{
		"manifest.yaml": manifest,
		"init.lua":      "function probe() return {v=2} end",
	})

	rec := postLuaPluginZip(t, "totally-unrelated-name-v2.zip", updateZip)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"update":"true"`)) {
		t.Errorf("response = %s; want update:true (this must be reported as an update, not a fresh install)", rec.Body.String())
	}

	// Must NOT have created a second plugin directory named after the zip.
	if _, err := os.Stat(filepath.Join(pluginsDir, "totally-unrelated-name-v2")); !os.IsNotExist(err) {
		t.Errorf("a second directory was created from the zip filename instead of updating %q in place", id)
	}

	// The existing plugin's own directory must now hold the *new* init.lua…
	got, err := os.ReadFile(filepath.Join(installDir, "init.lua"))
	if err != nil {
		t.Fatalf("read updated init.lua: %v", err)
	}
	if string(got) != "function probe() return {v=2} end" {
		t.Errorf("init.lua = %q; want the new content from the update ZIP", got)
	}

	// …while a file the update ZIP didn't include must survive untouched —
	// the property that makes "just re-upload a fresh zip" safe to do
	// without wiping a plugin's already-populated on-disk cache.
	cache, err := os.ReadFile(filepath.Join(installDir, "runtime_cache.json"))
	if err != nil {
		t.Fatalf("runtime_cache.json disappeared across the update: %v", err)
	}
	if string(cache) != `{"stale":false}` {
		t.Errorf("runtime_cache.json = %q; want it untouched by the update", cache)
	}

	if !engine.LuaPlugins.Has(id) {
		t.Errorf("plugin %q not registered after update", id)
	}
}

// TestUploadLuaPlugin_FreshInstallReportsNotAnUpdate is the negative
// counterpart: a genuinely new plugin id must not be misreported as an
// update.
func TestUploadLuaPlugin_FreshInstallReportsNotAnUpdate(t *testing.T) {
	tmp := t.TempDir()
	oldBase := core.BasePath
	core.BasePath = tmp
	t.Cleanup(func() { core.BasePath = oldBase })

	if err := os.MkdirAll(core.AppPath("plugins"), 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}

	const id = "brandnew"
	zipBytes := buildZipBytes(t, map[string]string{
		"manifest.yaml": "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n",
		"init.lua":      "function probe() return {} end",
	})
	rec := postLuaPluginZip(t, "brandnew.zip", zipBytes)
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(`"update":"true"`)) {
		t.Errorf("response = %s; a fresh install must not report update:true", rec.Body.String())
	}
	if !engine.LuaPlugins.Has(id) {
		t.Errorf("plugin %q not registered after fresh install", id)
	}
}

func withTempPluginsRoot(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	oldBase := core.BasePath
	core.BasePath = tmp
	t.Cleanup(func() { core.BasePath = oldBase })
	dir := core.AppPath("plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	return dir
}

// plugins/shared/*.lua is preloaded into every plugin's LState: an upload
// declaring id "shared" would run its code under other plugins' identity.
func TestUploadLuaPlugin_RejectsReservedSharedID(t *testing.T) {
	pluginsDir := withTempPluginsRoot(t)
	zipBytes := buildZipBytes(t, map[string]string{
		"manifest.yaml": "id: shared\nname: X\ndirect_egress: true\n",
		"init.lua":      "x = 1",
	})
	rec := postLuaPluginZip(t, "x.zip", zipBytes)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s; want 400", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "shared", "init.lua")); err == nil {
		t.Fatal("init.lua was written into plugins/shared")
	}
}

// An existing directory that isn't this plugin must not be merged into.
func TestUploadLuaPlugin_RejectsForeignExistingDir(t *testing.T) {
	pluginsDir := withTempPluginsRoot(t)
	foreign := filepath.Join(pluginsDir, "victim")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "data.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	zipBytes := buildZipBytes(t, map[string]string{
		"manifest.yaml": "id: victim\nname: X\ndirect_egress: true\n",
		"init.lua":      "x = 1",
	})
	rec := postLuaPluginZip(t, "x.zip", zipBytes)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, body=%s; want 409", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(foreign, "init.lua")); err == nil {
		t.Fatal("init.lua was merged into a foreign directory")
	}
}

// An update drops Lua modules the new version no longer ships, while
// keeping runtime data files.
func TestUploadLuaPlugin_UpdateRemovesOrphanModules(t *testing.T) {
	pluginsDir := withTempPluginsRoot(t)
	const id = "orphanplug"
	dir := filepath.Join(pluginsDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	for name, content := range map[string]string{
		"manifest.yaml":  manifest,
		"init.lua":       "function probe() return {} end",
		"old_module.lua": "return {}",
		"cache.json":     "{}",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })

	rec := postLuaPluginZip(t, "u.zip", buildZipBytes(t, map[string]string{
		"manifest.yaml": manifest,
		"init.lua":      "function probe() return {v=2} end",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "old_module.lua")); err == nil {
		t.Error("orphan module old_module.lua survived the update")
	}
	if _, err := os.Stat(filepath.Join(dir, "cache.json")); err != nil {
		t.Error("runtime data file cache.json must survive the update")
	}
}

// An update that doesn't load leaves the previous version installed and
// running.
func TestUploadLuaPlugin_FailedUpdateRestoresPreviousVersion(t *testing.T) {
	tmp := t.TempDir()
	oldBase := core.BasePath
	core.BasePath = tmp
	t.Cleanup(func() { core.BasePath = oldBase })

	const id = "rollbackplug"
	installDir := filepath.Join(core.AppPath("plugins"), id)
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	os.WriteFile(filepath.Join(installDir, "manifest.yaml"), []byte(manifest), 0o644)                       //nolint:errcheck
	os.WriteFile(filepath.Join(installDir, "init.lua"), []byte("function probe() return {v=1} end"), 0o644) //nolint:errcheck
	if err := engine.LuaPlugins.LoadPlugin(installDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })

	rec := postLuaPluginZip(t, "broken.zip", buildZipBytes(t, map[string]string{
		"manifest.yaml": manifest,
		"init.lua":      "this is not lua (",
	}))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body=%s; want 500", rec.Code, rec.Body.String())
	}
	if got, _ := os.ReadFile(filepath.Join(installDir, "init.lua")); string(got) != "function probe() return {v=1} end" {
		t.Fatalf("previous init.lua not restored: %q", got)
	}
	if !engine.LuaPlugins.Has(id) {
		t.Fatal("previous version not reloaded")
	}
	if left, _ := filepath.Glob(filepath.Join(core.AppPath("plugins"), ".backup-*")); len(left) != 0 {
		t.Fatalf("backup left behind: %v", left)
	}
}

// Re-uploading the installed version with the same files leaves the plugin
// alone (not stopped, not reloaded); the same version with different files
// is installed, flagged; force reinstalls even identical files.
func TestUploadLuaPlugin_SameVersion(t *testing.T) {
	tmp := t.TempDir()
	oldBase := core.BasePath
	core.BasePath = tmp
	t.Cleanup(func() { core.BasePath = oldBase })
	if err := os.MkdirAll(core.AppPath("plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	const id = "sameplug"
	manifest := "id: " + id + "\nname: T\nversion: \"1.0.0\"\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	v1 := buildZipBytes(t, map[string]string{"manifest.yaml": manifest, "init.lua": "function probe() return {v=1} end"})
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })

	if rec := postLuaPluginZip(t, "a.zip", v1); rec.Code != http.StatusOK {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	// A runtime file the plugin wrote: it doesn't make the copy "different".
	installDir := filepath.Join(core.AppPath("plugins"), id)
	if err := os.WriteFile(filepath.Join(installDir, "x_cache.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(installDir, "init.lua")
	before, _ := os.Stat(marker)

	rec := postLuaPluginZip(t, "a.zip", v1)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"unchanged":"true"`)) ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`"update":"false"`)) {
		t.Fatalf("same files: %d %s", rec.Code, rec.Body.String())
	}
	if after, _ := os.Stat(marker); !after.ModTime().Equal(before.ModTime()) {
		t.Error("identical upload rewrote the installed files")
	}
	if !engine.LuaPlugins.Has(id) {
		t.Fatal("plugin no longer loaded")
	}

	v1b := buildZipBytes(t, map[string]string{"manifest.yaml": manifest, "init.lua": "function probe() return {v=9} end"})
	rec = postLuaPluginZip(t, "a.zip", v1b)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"same_version":"true"`)) ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`"update":"true"`)) {
		t.Fatalf("same version, other files: %d %s", rec.Code, rec.Body.String())
	}
	if b, _ := os.ReadFile(marker); !bytes.Contains(b, []byte("v=9")) {
		t.Error("same version with different files was not installed")
	}

	// Forced (an online plugin's "force update"): identical files reinstalled.
	path := filepath.Join(tmp, "f.zip")
	if err := os.WriteFile(path, v1b, 0o644); err != nil {
		t.Fatal(err)
	}
	res, ierr := installPluginZip(path, true, "")
	if ierr != nil || res.Unchanged || !res.Update {
		t.Fatalf("forced: %+v %v", res, ierr)
	}
}
