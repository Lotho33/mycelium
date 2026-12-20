package engine

import (
	"context"
	"testing"
)

// A closed pool is terminal. Reload runs outside any lock (SetProxyAddr,
// hotReload) and can land on a pool whose plugin was UnloadPlugin'd in the
// meantime: rebuilding its states would leak `size` LStates nobody ever
// closes again.
func TestLuaPool_ReloadAfterCloseIsRefused(t *testing.T) {
	p, err := NewLuaPool(2, writeScript(t, "x = 1"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Close()

	if err := p.Reload(); err == nil {
		t.Fatal("Reload on a closed pool should fail")
	}
	if free, size := p.Stats(); free != 0 || size != 2 {
		t.Fatalf("after Reload on a closed pool: %d/%d free states, want 0 free", free, size)
	}
}

// Same for a state discarded after a timed-out call: the pool stays empty and
// no state is resurrected (DiscardAndReplace returns no error, so it does
// nothing).
func TestLuaPool_DiscardAndReplaceAfterCloseKeepsPoolEmpty(t *testing.T) {
	p, err := NewLuaPool(2, writeScript(t, "x = 1"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	L, _, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p.Close()

	p.DiscardAndReplace(L)
	if free, _ := p.Stats(); free != 0 {
		t.Fatalf("after DiscardAndReplace on a closed pool: %d free states, want 0", free)
	}
}
