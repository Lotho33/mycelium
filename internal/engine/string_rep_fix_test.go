package engine

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// newCappedRepState is a bare LState with the production stdlib lockdown (so
// the capped string.rep) but no pool around it.
func newCappedRepState(t *testing.T) *lua.LState {
	t.Helper()
	L := lua.NewState()
	lockdownStdlib(L)
	return L
}

// string.rep is Go code: the VM checks the call's context only between Lua
// instructions, so the loop inside it must honour the context itself. Without
// that, one plugin line runs on past the entrypoint timeout — callWithTimeout
// only stops waiting, the goroutine keeps burning a core on the state, and
// since a timed-out state is abandoned rather than closed
// (LuaPool.DiscardAndReplace) the LState and its goroutine leak for good.
//
// The call is driven synchronously (SetContext + CallByParam, as
// callWithTimeout does) so the elapsed time measures the work, not just the
// moment the caller gave up.
func TestCappedStringRep_StopsOnCallDeadline(t *testing.T) {
	const deadline = 20 * time.Millisecond
	cases := []struct {
		name string
		src  string
	}{
		// Cap-legal, but far over the budget (~175ms of pure Go loop).
		{"cap-sized result", fmt.Sprintf(`return string.rep("a", %d)`, maxStringRepBytes)},
		// An empty piece makes the cap vacuous (0*n == 0), so nothing bounded
		// this call at all.
		{"empty piece, huge count", `return string.rep("", 300000000)`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			L := newCappedRepState(t)
			defer L.Close()
			if err := L.DoString("function boom() " + c.src + " end"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			L.SetContext(ctx)
			defer L.RemoveContext()

			start := time.Now()
			err := L.CallByParam(lua.P{Fn: L.GetGlobal("boom"), NRet: 1, Protect: true})
			el := time.Since(start)
			if err == nil {
				t.Fatalf("string.rep ran to completion (%v) on a state whose context expired after %v", el, deadline)
			}
			if el > 10*deadline {
				t.Fatalf("the call needed %v to notice a %v deadline", el, deadline)
			}
		})
	}
}

// The cap must hold even when the size product overflows int64: (len(str) +
// len(sep)) * n wraps to a negative (or zero) value for a big enough n, which
// made the multiplicative check pass and let the builder grow until the Go
// runtime threw "out of memory" — an OOM kill of the whole server.
func TestStringRepOverCap_NoInt64Overflow(t *testing.T) {
	cap := big.NewInt(maxStringRepBytes)
	cases := []struct {
		total int // len(str) + len(sep), the per-repetition cost
		n     int
		why   string
	}{
		{1 << 20, 1 << 43, "2^20 * 2^43 = 2^63 bytes: the product wraps to -2^63"},
		{1 << 20, 1 << 44, "2^20 * 2^44 = 2^64 bytes: the product wraps to 0"},
		{1 << 24, 1 << 40, "2^24 * 2^40 = 2^64 bytes: the product wraps to 0"},
		{1 << 20, 1 << 30, "2^20 * 2^30 = 1 TiB: over the cap without overflowing"},
		{1 << 20, maxStringRepBytes >> 20, "exactly 32 MiB: allowed"},
		{1 << 20, (maxStringRepBytes >> 20) + 1, "32 MiB + 1 MiB: rejected"},
		{3, maxStringRepBytes / 3, "3 * 11184810 bytes: allowed"},
		{3, maxStringRepBytes/3 + 1, "3 * 11184811 bytes: rejected"},
	}
	for _, c := range cases {
		// The truth, computed where it cannot overflow.
		want := new(big.Int).Mul(big.NewInt(int64(c.total)), big.NewInt(int64(c.n))).Cmp(cap) > 0
		if got := stringRepOverCap(c.total, c.n); got != want {
			t.Errorf("stringRepOverCap(%d, %d) = %v, want %v — %s", c.total, c.n, got, want, c.why)
		}
	}
	// An empty piece has no bytes to cap, so the count itself is bounded.
	for _, c := range []struct {
		n    int
		want bool
	}{{1 << 40, true}, {1 << 62, true}, {maxStringRepBytes, false}, {1000, false}} {
		if got := stringRepOverCap(0, c.n); got != c.want {
			t.Errorf("stringRepOverCap(0, %d) = %v, want %v", c.n, got, c.want)
		}
	}
}

// End to end: the overflowing call must be rejected by the cap, not allocated.
// (Only ever run against the fixed code — the unfixed check lets it through and
// the builder then asks for 2^63 bytes.)
func TestCappedStringRep_RejectsOverflowingRep(t *testing.T) {
	L := newCappedRepState(t)
	defer L.Close()
	if err := L.DoString(`
		ok, err = pcall(string.rep, string.rep("a", 1048576), 8796093022208)
		msg = tostring(err)
	`); err != nil {
		t.Fatal(err)
	}
	if L.GetGlobal("ok") != lua.LFalse {
		t.Fatalf("string.rep with an overflowing size was allowed (err=%v)", L.GetGlobal("msg"))
	}
	if got := L.GetGlobal("msg").String(); !strings.Contains(got, "string.rep") {
		t.Errorf("error %q does not mention string.rep", got)
	}
}
