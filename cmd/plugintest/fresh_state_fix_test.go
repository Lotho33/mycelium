package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Il tool promette che "each file runs in a fresh state", ma gli indici
// (mycelium.index) e i rate limiter (mycelium.ratelimit) stanno in store
// globali del processo keyed sull'id del plugin: senza un reset il secondo
// file vede quello che il primo ha pubblicato/pausato, e il verdetto dipende
// dall'ordine dei file sulla command line.
func TestFreshStatePerFile_DoesNotLeakIndexAndLimiter(t *testing.T) {
	dir := writePlugin(t)
	first := writeTest(t, `
local b = mycelium.index.builder()
b:add({ id = "1", title = "FROM FILE 1" }, "all")
local n, err = b:publish("catalog")
check(n == 1 and err == nil, "publish fallito: " .. tostring(err))
mycelium.ratelimit.set("api", 100)
mycelium.ratelimit.pause("api", 60)
check(mycelium.index.has("catalog"), "il primo file ha pubblicato l'indice")
check(mycelium.ratelimit.wait("api", 0) == false, "il primo file ha in pausa il bucket")
`)
	if err := runFile(dir, first, nil); err != nil {
		t.Fatalf("primo file: %v", err)
	}

	second := writeTest(t, `
check(mycelium.index.has("catalog") == false, "l'indice del file precedente e' ancora visibile")
check(mycelium.index.get("catalog", "all") == nil, "i record del file precedente sono ancora leggibili")
check(mycelium.ratelimit.wait("api", 0) == true, "il rate limiter in pausa del file precedente e' ancora attivo")
`)
	err := runFile(dir, second, nil)
	if err != nil {
		t.Fatalf("lo stato del primo file e' sopravvissuto al secondo: %v", err)
	}

	// Il terzo file ricomincia da zero anche dopo il secondo.
	third := writeTest(t, `check(mycelium.index.has("catalog") == false, "indice non azzerato")`)
	if err := runFile(dir, third, nil); err != nil {
		t.Fatalf("terzo file: %v", err)
	}
}

// Un init.lua che configura il proprio stato al caricamento non deve essere
// privato di quello: il reset vale per il file, non per il caricamento del
// plugin (che avviene di nuovo a ogni file).
func TestFreshStatePerFile_KeepsWhatInitLuaSetsAtLoad(t *testing.T) {
	dir := writePlugin(t)
	initLua := `
mycelium.ratelimit.set("api", 0.5)
local b = mycelium.index.builder()
b:add("from-init", "all")
local n, err = b:publish("boot")
if err then error("publish: " .. tostring(err)) end
`
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(initLua), 0o644); err != nil {
		t.Fatal(err)
	}
	file := writeTest(t, `
check(mycelium.index.has("boot"), "l'indice creato da init.lua deve esserci")
check(mycelium.ratelimit.wait("api", 0) == true, "il primo token del bucket di init.lua")
check(mycelium.ratelimit.wait("api", 0) == false, "il bucket di init.lua deve limitare il secondo token")
`)
	if err := runFile(dir, file, nil); err != nil {
		t.Fatalf("primo file: %v", err)
	}
	// Il secondo file ricarica init.lua: stato presente anche lì.
	if err := runFile(dir, file, nil); err != nil {
		if strings.Contains(err.Error(), "l'indice creato da init.lua") {
			t.Fatalf("init.lua privata del suo stato: %v", err)
		}
		t.Fatalf("secondo file: %v", err)
	}
}
