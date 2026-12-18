package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
)

// setupFileEditorPlugin points core.BasePath at a fresh temp dir and creates
// a plugin directory under plugins/ with a valid manifest.yaml. The editor
// handlers resolve plugin_id through findLuaPluginDir, which only reads the
// filesystem, so no engine, Redis or network state is involved.
func setupFileEditorPlugin(t *testing.T, id string) string {
	t.Helper()
	oldBase := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() { core.BasePath = oldBase })

	dir := core.AppPath("plugins", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	manifest := "id: " + id + "\nname: T\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest.yaml: %v", err)
	}
	return dir
}

func writeEditorPluginFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func listEditorFilesRequest(t *testing.T, pluginID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/lua-plugins/files/"+pluginID, nil)
	req.SetPathValue("plugin_id", pluginID)
	rec := httptest.NewRecorder()
	listLuaPluginFiles(rec, req)
	return rec
}

func getEditorFileRequest(t *testing.T, pluginID, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/lua-plugins/file/"+pluginID+query, nil)
	req.SetPathValue("plugin_id", pluginID)
	rec := httptest.NewRecorder()
	getLuaPluginFile(rec, req)
	return rec
}

func putEditorFileRequest(t *testing.T, pluginID, query, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/admin/lua-plugins/file/"+pluginID+query, strings.NewReader(body))
	req.SetPathValue("plugin_id", pluginID)
	rec := httptest.NewRecorder()
	putLuaPluginFile(rec, req)
	return rec
}

func TestListLuaPluginFiles_UnknownPlugin404(t *testing.T) {
	setupFileEditorPlugin(t, "editor-list")
	rec := listEditorFilesRequest(t, "no-such-plugin")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body=%s; want 404", rec.Code, rec.Body.String())
	}
}

// The listing shows editable regular files (at any depth) and skips
// non-editable extensions, symlinks, and files over the editor cap.
func TestListLuaPluginFiles_OnlyEditableRegularFiles(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-list")
	writeEditorPluginFile(t, dir, "init.lua", "return {}")
	writeEditorPluginFile(t, dir, "data/config.yml", "a: 1")
	writeEditorPluginFile(t, dir, "data/deep/x.json", "{}")
	writeEditorPluginFile(t, dir, "icon.svg", "<svg/>")
	writeEditorPluginFile(t, dir, "run.sh", "#!/bin/sh")

	// Symlink to an editable file outside the plugin dir: must be skipped.
	outside := t.TempDir()
	writeEditorPluginFile(t, outside, "outside.lua", "-- outside")
	if err := os.Symlink(filepath.Join(outside, "outside.lua"), filepath.Join(dir, "link.lua")); err != nil {
		t.Fatal(err)
	}

	// Sparse file over editorMaxFileBytes: must be skipped.
	big, err := os.Create(filepath.Join(dir, "big.lua"))
	if err != nil {
		t.Fatal(err)
	}
	if err := big.Truncate(editorMaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	big.Close()

	rec := listEditorFilesRequest(t, "editor-list")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q; want application/json", ct)
	}
	var entries []struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatalf("decode listing: %v (body=%s)", err, rec.Body.String())
	}
	byPath := map[string]int64{}
	for _, e := range entries {
		byPath[e.Path] = e.Size
	}
	for _, want := range []string{"init.lua", "manifest.yaml", "data/config.yml", "data/deep/x.json"} {
		if _, ok := byPath[want]; !ok {
			t.Errorf("%q missing from listing (got %v)", want, byPath)
		}
	}
	if byPath["init.lua"] != int64(len("return {}")) {
		t.Errorf("init.lua size = %d; want %d", byPath["init.lua"], len("return {}"))
	}
	for _, skip := range []string{"icon.svg", "run.sh", "link.lua", "big.lua"} {
		if _, ok := byPath[skip]; ok {
			t.Errorf("%q must not be listed", skip)
		}
	}
}

func TestGetLuaPluginFile_UnknownPlugin404(t *testing.T) {
	setupFileEditorPlugin(t, "editor-get")
	rec := getEditorFileRequest(t, "no-such-plugin", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d; want 404", rec.Code)
	}
}

// Without ?path= the handler defaults to init.lua.
func TestGetLuaPluginFile_DefaultsToInitLua(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-get")
	writeEditorPluginFile(t, dir, "init.lua", "function probe() return 1 end")

	rec := getEditorFileRequest(t, "editor-get", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	var got struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, rec.Body.String())
	}
	if got.Path != "init.lua" || got.Content != "function probe() return 1 end" {
		t.Errorf("response = %+v", got)
	}
}

func TestGetLuaPluginFile_ExplicitNestedPath(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-get")
	writeEditorPluginFile(t, dir, "sub/mod.lua", "-- mod")

	rec := getEditorFileRequest(t, "editor-get", "?path=sub/mod.lua")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	var got struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Path != "sub/mod.lua" || got.Content != "-- mod" {
		t.Errorf("response = %+v", got)
	}
}

// Non-editable extensions, traversal, symlinked files and symlinked parent
// directories are all rejected with 400 before anything is read.
func TestGetLuaPluginFile_RejectsBadPaths(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-get")
	writeEditorPluginFile(t, dir, "icon.svg", "<svg/>")
	writeEditorPluginFile(t, dir, "run.sh", "#!/bin/sh")
	writeEditorPluginFile(t, dir, "secret.lua", "-- secret")

	outside := t.TempDir()
	writeEditorPluginFile(t, outside, "outside.lua", "-- outside")
	if err := os.Symlink(filepath.Join(outside, "outside.lua"), filepath.Join(dir, "link.lua")); err != nil {
		t.Fatal(err)
	}
	// A directory inside the plugin that is a symlink pointing outside.
	if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"icon.svg", "run.sh", "../secret.lua", "link.lua", "sub/outside.lua"} {
		rec := getEditorFileRequest(t, "editor-get", "?path="+rel)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, body=%s; want 400", rel, rec.Code, rec.Body.String())
		}
	}
}

func TestGetLuaPluginFile_MissingFile404(t *testing.T) {
	setupFileEditorPlugin(t, "editor-get")
	rec := getEditorFileRequest(t, "editor-get", "?path=nope.lua")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d; want 404", rec.Code)
	}
}

func TestGetLuaPluginFile_TooLarge413(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-get")
	big, err := os.Create(filepath.Join(dir, "big.lua"))
	if err != nil {
		t.Fatal(err)
	}
	if err := big.Truncate(editorMaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	big.Close()

	rec := getEditorFileRequest(t, "editor-get", "?path=big.lua")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d; want 413", rec.Code)
	}
}

func TestPutLuaPluginFile_InvalidJSON400(t *testing.T) {
	setupFileEditorPlugin(t, "editor-put")
	rec := putEditorFileRequest(t, "editor-put", "", "not json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s; want 400", rec.Code, rec.Body.String())
	}
}

func TestPutLuaPluginFile_UnknownPlugin404(t *testing.T) {
	setupFileEditorPlugin(t, "editor-put")
	rec := putEditorFileRequest(t, "no-such-plugin", "", `{"content":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d; want 404", rec.Code)
	}
}

func TestPutLuaPluginFile_RejectsBadPath400(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-put")
	writeEditorPluginFile(t, dir, "icon.svg", "<svg/>")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link.lua")); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"icon.svg", "../evil.lua", "link.lua"} {
		rec := putEditorFileRequest(t, "editor-put", "?path="+rel, `{"content":"x"}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, body=%s; want 400", rel, rec.Code, rec.Body.String())
		}
	}
	// Nothing was written outside the plugin dir.
	if _, err := os.Stat(filepath.Join(dir, "..", "evil.lua")); !os.IsNotExist(err) {
		t.Errorf("traversal write escaped the plugin dir")
	}
}

// A successful PUT overwrites init.lua (no ?path=) or creates the file, and
// leaves no .tmp residue behind.
func TestPutLuaPluginFile_WritesContent(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-put")
	writeEditorPluginFile(t, dir, "init.lua", "-- old")
	writeEditorPluginFile(t, dir, "sub/keep.lua", "-- keep")

	rec := putEditorFileRequest(t, "editor-put", "", `{"content":"-- v2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Errorf("body = %s; want ok:true", rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(dir, "init.lua"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "-- v2" {
		t.Errorf("init.lua = %q; want %q", got, "-- v2")
	}

	rec = putEditorFileRequest(t, "editor-put", "?path=sub/new.lua", `{"content":"-- new"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s; want 200", rec.Code, rec.Body.String())
	}
	got, err = os.ReadFile(filepath.Join(dir, "sub", "new.lua"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "-- new" {
		t.Errorf("sub/new.lua = %q; want %q", got, "-- new")
	}

	tmps, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tmps) != 0 {
		t.Errorf("temp files left behind: %v", tmps)
	}
	tmps, err = filepath.Glob(filepath.Join(dir, "sub", "*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tmps) != 0 {
		t.Errorf("temp files left behind in sub/: %v", tmps)
	}
}

// The tmp+rename write fails (500) when the destination is a directory: the
// rename onto a directory is refused and the tmp file is cleaned up.
func TestPutLuaPluginFile_DestinationIsDirectory500(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-put")
	if err := os.Mkdir(filepath.Join(dir, "block.lua"), 0o755); err != nil {
		t.Fatal(err)
	}

	rec := putEditorFileRequest(t, "editor-put", "?path=block.lua", `{"content":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body=%s; want 500", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "block.lua.tmp")); !os.IsNotExist(err) {
		t.Errorf("tmp file not cleaned up after failed rename")
	}
}

// The tmp write itself fails (500) when the .tmp path already exists as a
// directory; the real file is never created.
func TestPutLuaPluginFile_TmpWriteFails500(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-put")
	if err := os.Mkdir(filepath.Join(dir, "blocked.lua.tmp"), 0o755); err != nil {
		t.Fatal(err)
	}

	rec := putEditorFileRequest(t, "editor-put", "?path=blocked.lua", `{"content":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body=%s; want 500", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked.lua")); !os.IsNotExist(err) {
		t.Errorf("file was created despite the tmp write failure")
	}
}
