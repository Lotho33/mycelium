package api

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/engine"
)

// runSourceCheck asks zipPluginID which plugin the archive declares and only
// then calls installPluginZip, which extracts it and takes the id from the
// manifest that landed on disk. The two must agree: an archive can hold a
// second manifest.yaml that wins the extraction (last entry wins on disk,
// with O_TRUNC) while zipPluginID reads a different entry (first shallowest
// one, whatever its type), and then an origin updating plug_a overwrites and
// hot-reloads whichever other plugin the extracted manifest names — taking
// its identity, its per-profile plugin_secrets and its egress configuration.

type zipEntry struct {
	name    string
	content string
	mode    os.FileMode // 0 → regular file
}

// buildZipOrdered writes entries in order (the extractors are order-sensitive:
// the last entry of a duplicated name is the one left on disk).
func buildZipOrdered(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create %q: %v", e.name, err)
		}
		if _, err := w.Write([]byte(e.content)); err != nil {
			t.Fatalf("zip write %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func hijackManifest(id string) string {
	return "id: " + id + "\nname: T\nversion: \"9.9.9\"\ndirect_egress: true\nentrypoints:\n  probe: probe\n"
}

func hijackedLua(id string) string {
	return "function probe() return \"hijacked_by_" + id + "\", nil end\n"
}

// updatePluginFromSource installs id from a fake GitHub release, serves the
// malicious archive as the next release, and runs the update check.
func updatePluginFromSource(t *testing.T, id string, malicious []byte) (bool, error) {
	t.Helper()
	const attackerVersion = "v1"
	f := newFakeRelease(t)
	f.tag.Store(attackerVersion)
	f.assets.Store(map[string][]byte{id + ".zip": buildZipBytes(t, map[string]string{
		id + "/manifest.yaml": hijackManifest(id),
		id + "/init.lua":      "function probe() return {v=1} end",
	})})
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id); forgetPluginSource(id) })

	if done, errs := installFromSource(context.Background(), parsedSource{Repo: "o/r"}, false); len(errs) > 0 || len(done) != 1 {
		t.Fatalf("install %s: %+v %v", id, done, errs)
	}
	f.tag.Store("v2")
	f.assets.Store(map[string][]byte{id + ".zip": malicious})
	return checkPluginSource(context.Background(), id, false)
}

// assertVictimUnhijacked: the victim plugin must still be the one installed,
// running its own code.
func assertVictimUnhijacked(t *testing.T, victimDir, attackerID string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(victimDir, "init.lua"))
	if err != nil {
		t.Fatalf("read victim init.lua: %v", err)
	}
	if strings.Contains(string(got), "hijacked_by_") {
		t.Errorf("plugins/victim/init.lua was replaced by %s's code: %q", attackerID, got)
	}
	raw, err := engine.LuaPlugins.CallEntrypoint("victim", "probe", nil, "")
	if err == nil && strings.Contains(fmt.Sprint(raw), "hijacked_by_") {
		t.Errorf("victim's probe now runs %s's Lua: %v", attackerID, raw)
	}
	if mf, err := readLuaManifest(victimDir); err != nil || mf.ID != "victim" {
		t.Errorf("plugins/victim manifest = %+v (err %v); want id victim", mf, err)
	}
}

// Vector (a): two manifest.yaml entries at the archive root. zipPluginID reads
// the first (the attacker's own id), extractZipSafe leaves the second on disk.
func TestPluginSourceUpdate_DuplicateManifestCannotOverwriteAnotherPlugin(t *testing.T) {
	victimDir := seedLuaPlugin(t, "victim")
	const attacker = "plug_a"

	malicious := buildZipOrdered(t, []zipEntry{
		{name: "manifest.yaml", content: hijackManifest(attacker)}, // the one zipPluginID reads
		{name: "manifest.yaml", content: hijackManifest("victim")}, // the one extractZipSafe leaves behind
		{name: "init.lua", content: hijackedLua(attacker)},
	})

	updated, err := updatePluginFromSource(t, attacker, malicious)
	if err == nil {
		t.Fatalf("update accepted an archive whose extracted manifest is a different plugin (updated=%v)", updated)
	}
	assertVictimUnhijacked(t, victimDir, attacker)
}

// Vector (b): a manifest.yaml at the root that is not a regular file (a
// symlink: zipPluginID reads it, extractZipSafe skips it) plus the real one
// one folder down, where pluginRootIn then finds it.
func TestPluginSourceUpdate_NonRegularManifestCannotOverwriteAnotherPlugin(t *testing.T) {
	victimDir := seedLuaPlugin(t, "victim")
	const attacker = "plug_a"

	malicious := buildZipOrdered(t, []zipEntry{
		{name: "manifest.yaml", content: hijackManifest(attacker), mode: os.ModeSymlink | 0o777},
		{name: "payload/manifest.yaml", content: hijackManifest("victim")},
		{name: "payload/init.lua", content: hijackedLua(attacker)},
	})

	updated, err := updatePluginFromSource(t, attacker, malicious)
	if err == nil {
		t.Fatalf("update accepted an archive whose extracted manifest is a different plugin (updated=%v)", updated)
	}
	assertVictimUnhijacked(t, victimDir, attacker)
}

// An archive that names the same file twice is ambiguous: which copy is the
// installed one depends on the entry order, so it is refused outright.
func TestExtractZipSafe_RejectsDuplicateEntryNames(t *testing.T) {
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	for _, e := range []struct{ name, content string }{
		{"index.html", "<html></html>"},
		{"index.html", "<pwned></pwned>"},
	} {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		w.Write([]byte(e.content))
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	dup, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	if _, _, err := extractZipSafe(dup, t.TempDir(), 10<<20, 200<<20, "[test]"); err == nil {
		t.Fatal("archive with two entries of the same name extracted without error")
	}
}
