package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Sul server managers.Settings.Load() avviene prima del caricamento dei
// plugin (cmd/server/main.go), quindi init.lua e i moduli precaricati possono
// leggere le impostazioni globali al load time e costruire base URL e chiavi
// da esse. In plugintest i -set scrivevano in Settings dopo
// engine.NewPluginTestState, che esegue init.lua e require dei moduli dentro
// LuaPool.newState: al caricamento il valore era "" e giusto solo durante la
// run, così un plugin che funziona in produzione falliva i test (o l'autore
// "aggiustava" il plugin per il harness rompendo il server).
func TestRunFile_SettingsVisibleAtPluginLoad(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"manifest.yaml": `id: "loadprobe"
name: "Load probe"
version: "1.0.0"
entrypoints:
  search: "search_items"
`,
		// Un plugin reale fa `local TOKEN = mycelium.context.get_global_setting(...)`
		// a load time: il valore deve essere quello del -set, non "".
		"init.lua": `LOAD_TOKEN = mycelium.context.get_global_setting("load_token")

function search_items(args)
  return { loaded = LOAD_TOKEN, live = mycelium.context.get_global_setting("load_token") }
end
`,
		"mod.lua": `MOD_TOKEN = mycelium.context.get_global_setting("load_token")
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	file := writeTest(t, `
require("mod")
local res = search_items({})
check(res.loaded == "secret", "init.lua non vede l'impostazione al caricamento (valore: " .. tostring(res.loaded) .. ")")
check(res.live == "secret", "l'entrypoint non vede l'impostazione (valore: " .. tostring(res.live) .. ")")
check(MOD_TOKEN == "secret", "il modulo precaricato non vede l'impostazione al caricamento")
`)
	if err := runFile(dir, file, []string{"load_token=secret"}); err != nil {
		t.Fatal(err)
	}
}
