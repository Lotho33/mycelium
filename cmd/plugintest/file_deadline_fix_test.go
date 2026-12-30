package main

import (
	"strings"
	"testing"
	"time"
)

// Un file di test che non termina — un ciclo vuoto (while true do end), una
// paginazione il cui cursore non avanza mai, un ratelimit.wait su un bucket
// rallentato troppo — tiene plugintest agganciato per sempre a CPU 100% senza
// stampare nulla: lo stato del plugin esce da newState senza context
// (LuaPool.newState finisce con sc.reset() + L.RemoveContext(), che rimette la
// VM sul mainLoop senza controlli di ctx), quindi la PCall di runFile non ha
// nessuna deadline. Gli entrypoint di produzione sono invece limitati da
// callWithTimeout; in una CI che lancia i test di tutti i plugin un solo file
// bloccato ferma la coda.
func TestRunFile_BusyLoopIsCutOff(t *testing.T) {
	dir := writePlugin(t)
	file := writeTest(t, `while true do end`)

	old := testFileTimeout
	testFileTimeout = 250 * time.Millisecond
	defer func() { testFileTimeout = old }()

	const wait = 20 * time.Second
	done := make(chan error, 1)
	go func() { done <- runFile(dir, file, nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("`while true do end` terminato senza errore")
		}
		if !strings.Contains(err.Error(), testFileTimeout.String()) {
			t.Fatalf("il file non e' stato tagliato dalla deadline: %v", err)
		}
	case <-time.After(wait):
		t.Fatalf("runFile e' ancora in esecuzione dopo %s su `while true do end`", wait)
	}

	// La deadline non deve toccare un file che termina.
	if err := runFile(dir, writeTest(t, `check(true, "ok")`), nil); err != nil {
		t.Fatalf("file veloce fallito con la deadline attiva: %v", err)
	}
}
