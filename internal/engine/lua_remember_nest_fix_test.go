package engine

import (
	"context"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// A plugin that calls mycelium.cache.remember inside its own fn with the SAME
// key (a recursive cache/retry helper wrapping one key) must not wait on the
// flight it leads itself: f.done is closed by the leader's deferred finish,
// which runs only after the outer fn returns, and that fn is the one blocked.
// Without the leader identity check the call hangs for its whole budget (90s
// default, 15 min for a task, forever in plugintest, where the scope has no
// ctx) and then fails with "call ended while waiting".
func TestRememberNestedSameKeyDoesNotWaitOnItsOwnFlight(t *testing.T) {
	L := lua.NewState()
	defer L.Close()
	scope := &callScope{}
	attachScope(L, scope)
	RegisterSDK(L, SDKOpts{PluginID: "remember-nest-fix"}, scopeOf(L))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	scope.set(ctx, "", false, "", nil)

	const src = `
	  local calls = 0
	  local function get(id)
	    return mycelium.cache.remember("item:"..id, 300, function()
	      calls = calls + 1
	      if calls == 1 then
	        return mycelium.cache.remember("item:"..id, 300, function() return "v" end)
	      end
	      return "v"
	    end)
	  end
	  local v, hit = get("7")
	  if v ~= "v" then error("got "..tostring(v), 0) end
	  if hit then error("expected hit=false, got true", 0) end
	`

	start := time.Now()
	if err := L.DoString(src); err != nil {
		t.Fatalf("nested remember on the same key: %v (after %v)", err, time.Since(start))
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("nested remember took %v, want it to return immediately", d)
	}
	// The flight must be gone, or the next call for the key would join one
	// nobody will ever finish.
	rk := "mycelium:plugin:remember-nest-fix:cache:item:7"
	rememberFlights.mu.Lock()
	_, left := rememberFlights.m[rk]
	rememberFlights.mu.Unlock()
	if left {
		t.Fatalf("flight for %q left in rememberFlights", rk)
	}
}

// The point of the flight is coalescing across states: a different LState
// asking for the same key still waits for the leader instead of recomputing.
func TestRememberStillCoalescesAcrossStates(t *testing.T) {
	const key = "cross-state"

	gate := make(chan struct{})
	newState := func() *lua.LState {
		L := lua.NewState()
		scope := &callScope{}
		attachScope(L, scope)
		RegisterSDK(L, SDKOpts{PluginID: "remember-cross"}, scopeOf(L))
		scope.set(context.Background(), "", false, "", nil)
		L.SetGlobal("gate", L.NewFunction(func(*lua.LState) int {
			<-gate
			return 0
		}))
		return L
	}

	leader := newState()
	defer leader.Close()
	leaderDone := make(chan error, 1)
	go func() {
		leaderDone <- leader.DoString(`
		  v, hit = mycelium.cache.remember("` + key + `", 300, function() gate() return "v" end)
		  if v ~= "v" or hit then error("leader got "..tostring(v).." "..tostring(hit), 0) end`)
	}()

	time.Sleep(50 * time.Millisecond) // let the leader take the flight

	follower := newState()
	defer follower.Close()
	followerDone := make(chan error, 1)
	go func() {
		followerDone <- follower.DoString(`
		  v, hit = mycelium.cache.remember("` + key + `", 300, function() error("recomputed", 0) end)
		  if v ~= "v" or not hit then error("follower got "..tostring(v).." "..tostring(hit), 0) end`)
	}()

	time.Sleep(50 * time.Millisecond)
	close(gate)

	if err := <-leaderDone; err != nil {
		t.Fatalf("leader: %v", err)
	}
	if err := <-followerDone; err != nil {
		t.Fatalf("follower: %v", err)
	}
}
