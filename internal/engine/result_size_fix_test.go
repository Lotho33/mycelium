package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// loadHugeResultPlugin installs a plugin whose search returns a handful of
// very long strings: few tables, so the conversion guard (which counts tables
// and depth) lets it through, but tens of megabytes of JSON.
func loadHugeResultPlugin(t *testing.T, id string, count, bytesEach int) *LuaPluginManager {
	t.Helper()
	dir := writeTestPlugin(t,
		"id: "+id+"\nname: T\npool_size: 1\nentrypoints:\n  search: search\n",
		fmt.Sprintf(`function search(args)
  local out = {}
  local chunk = string.rep("x", %d)
  for i = 1, %d do out[i] = chunk end
  return { items = out }
end`, bytesEach, count))
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	return m
}

// A plugin that returns enormous data must not be able to push tens of
// megabytes through the server: the result is serialised while the plugin's
// state is held, copied for every caller waiting on the same flight, and kept
// in the read cache for 30s. The conversion guard stops cycles and table
// blow-ups, but counts tables, not bytes.
func TestCallEntrypointJSONCtx_HugeResultIsRefused(t *testing.T) {
	m := loadHugeResultPlugin(t, "t.bigresult", 80, 512*1024) // ~40 MiB of JSON

	start := time.Now()
	got, err := m.CallEntrypointJSONCtx(context.Background(), "t.bigresult", "search", nil, "")
	el := time.Since(start)
	if err == nil {
		t.Fatalf("il plugin ha restituito %d byte di JSON senza che il server lo rifiutasse (in %s)", len(got), el)
	}
	if !strings.Contains(err.Error(), "32") {
		t.Errorf("l'errore non dice il limite: %v", err)
	}
}

// The other side: an ordinary result keeps working, so the cap is not a new
// way for a plugin to fail.
func TestCallEntrypointJSONCtx_OrdinaryResultStillPasses(t *testing.T) {
	m := loadHugeResultPlugin(t, "t.bigresult.ok", 20, 1024) // ~20 KiB
	got, err := m.CallEntrypointJSONCtx(context.Background(), "t.bigresult.ok", "search", nil, "")
	if err != nil {
		t.Fatalf("un risultato di 20 KiB è stato rifiutato: %v", err)
	}
	if !strings.Contains(string(got), "items") {
		t.Errorf("risultato inatteso: %q", got[:min(len(got), 80)])
	}
}
