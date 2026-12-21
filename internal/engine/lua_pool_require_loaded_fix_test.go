package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// lua.NewState() runs OpenLibs(), and every opener calls RegisterModule, which
// stores the ORIGINAL library table in the registry's _LOADED — i.e. in
// package.loaded. Nilling the globals is not enough: loRequire returns
// _LOADED[name] before it looks at the loaders, so a one-line plugin gets
// require("os").execute (process control) and require("io").open (arbitrary
// file access) whatever lockdownStdlib did to the globals, package.path or
// _LOADERS. package.loaded must end up holding exactly what the globals expose.
func TestLuaPool_RequireCannotReachLockedDownModules(t *testing.T) {
	script := writeScript(t, `
		r = {}
		-- What require() hands back for every library lockdownStdlib closes.
		local function reach(name, fn)
			local ok, m = pcall(require, name)
			if not ok then return "error" end
			if type(m) ~= "table" then return type(m) end
			return tostring(m[fn])
		end
		r["os_execute"]     = reach("os", "execute")
		r["os_exit"]        = reach("os", "exit")
		r["os_setenv"]      = reach("os", "setenv")
		r["os_remove"]      = reach("os", "remove")
		r["os_rename"]      = reach("os", "rename")
		r["os_getenv"]      = reach("os", "getenv")
		r["os_tmpname"]     = reach("os", "tmpname")
		r["os_setlocale"]   = reach("os", "setlocale")
		r["io_open"]        = reach("io", "open")
		r["io_lines"]       = reach("io", "lines")
		r["debug_setupvalue"] = reach("debug", "setupvalue")
		r["debug_getfenv"]    = reach("debug", "getfenv")
		r["coroutine_wrap"]   = reach("coroutine", "wrap")
		-- The same tables read straight out of the registry-backed package.loaded.
		r["loaded_os_execute"]   = tostring(package.loaded.os and package.loaded.os.execute)
		r["loaded_io"]           = tostring(package.loaded.io)
		r["loaded_debug"]        = tostring(package.loaded.debug)
		r["loaded_coroutine"]    = tostring(package.loaded.coroutine)
		-- package.loaded must be the globals: same table, not a copy.
		r["same_as_global_os"]   = tostring(require("os") == os)
		-- What plugins legitimately use must keep working.
		r["os_time_type"]        = type(os.time)
		r["os_date_type"]        = type(os.date)
		r["req_os_time_type"]    = type(require("os").time)
		r["require_os_date"]     = tostring(require("os").date("%Y") ~= nil)
		pcall(require, "helper")
		r["helper"]              = tostring(helper_value)
	`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(script), "helper.lua"),
		[]byte(`helper_value = 42`), 0o644); err != nil {
		t.Fatal(err)
	}

	pool, err := NewLuaPool(1, script, nil, nil)
	if err != nil {
		t.Fatalf("pool init: %v", err)
	}
	defer pool.Close()

	L, release, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	tbl, ok := L.GetGlobal("r").(*lua.LTable)
	if !ok {
		t.Fatal("results global not set")
	}
	got := map[string]string{}
	tbl.ForEach(func(k, v lua.LValue) { got[k.String()] = v.String() })

	// Every closed function must be unreachable, whether require() fails or
	// returns the reduced table.
	for _, k := range []string{
		"os_execute", "os_exit", "os_setenv", "os_remove", "os_rename",
		"os_getenv", "os_tmpname", "os_setlocale",
		"io_open", "io_lines", "debug_setupvalue", "debug_getfenv",
		"coroutine_wrap", "loaded_os_execute",
	} {
		if v := got[k]; v != "nil" && v != "error" {
			t.Errorf("require() reaches %s = %q, want nil or error", k, v)
		}
	}
	for _, k := range []string{"loaded_io", "loaded_debug", "loaded_coroutine"} {
		if got[k] != "nil" {
			t.Errorf("package.loaded.%s = %q, want nil", k[len("loaded_"):], got[k])
		}
	}
	if got["same_as_global_os"] != "true" {
		t.Errorf("require(\"os\") == os is %q, want true (package.loaded must mirror the globals)", got["same_as_global_os"])
	}
	if got["os_time_type"] != "function" || got["os_date_type"] != "function" {
		t.Errorf("os.time/os.date globals = %q/%q, want functions", got["os_time_type"], got["os_date_type"])
	}
	if got["req_os_time_type"] != "function" {
		t.Errorf("require(\"os\").time = %q, want function", got["req_os_time_type"])
	}
	if got["require_os_date"] != "true" {
		t.Errorf("require(\"os\").date() = %q, want true", got["require_os_date"])
	}
	// Modules registered with PreloadModule still resolve through package.preload.
	if got["helper"] != "42" {
		t.Errorf("plugin preload module: helper_value = %q, want 42", got["helper"])
	}
}

// Same escape, end to end: a plugin loaded through the real manager path (the
// one an admin ZIP upload takes) must not be able to run a system command or
// read a file outside its own directory.
func TestLoadPlugin_RequireEscapeCannotRunCommandsOrReadFiles(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("FILE-FUORI-DALLA-SANDBOX"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outside, "escaped.txt")

	dir := writeTestPlugin(t,
		"id: t.requireloaded\nname: T\ndirect_egress: true\npool_size: 1\nentrypoints:\n  probe: probe\n",
		`function probe(args)
			local out = {}
			local ok, osmod = pcall(require, "os")
			out.require_os = tostring(ok)
			out.execute = tostring(ok and osmod.execute)
			out.exit = tostring(ok and osmod.exit)
			local ran, code = pcall(function() return require("os").execute("touch " .. args.marker) end)
			out.exec_returned = tostring(ran)
			out.exec_code = tostring(code)
			local iok, iom = pcall(require, "io")
			out.io_available = tostring(iok)
			out.read = "not-read"
			if iok then
				local fh = iom.open(args.secret)
				if fh then
					out.read = fh:read("*a")
					fh:close()
				end
			end
			out.helper = tostring(helper_value)
			return out
		end`)
	if err := os.WriteFile(filepath.Join(dir, "helper.lua"),
		[]byte(`helper_value = 42`), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	raw, err := m.CallEntrypointJSONCtx(context.Background(), "t.requireloaded", "probe",
		map[string]any{"marker": marker, "secret": secret}, "")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}

	if out["execute"] != "nil" {
		t.Errorf("require(\"os\").execute = %q, want nil", out["execute"])
	}
	if out["exit"] != "nil" {
		t.Errorf("require(\"os\").exit = %q, want nil", out["exit"])
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("ESCAPE: the plugin ran a system command through require(\"os\").execute")
	}
	if out["io_available"] != "false" {
		t.Errorf("require(\"io\") succeeded (%q), want it unavailable", out["io_available"])
	}
	if out["read"] != "not-read" {
		t.Errorf("ESCAPE: the plugin read %q through require(\"io\")", out["read"])
	}
	if out["helper"] != "42" {
		t.Errorf("plugin preload module: helper_value = %q, want 42", out["helper"])
	}
}
