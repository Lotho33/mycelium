package engine

import (
	"net/http"
	"runtime"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// mycelium.network.fetch read its optional opts with L.OptTable(2, L.NewTable()).
// Go evaluates the default eagerly (gopher-lua/auxlib.go: OptTable returns d only
// when the argument is nil), so every call built a 32-slot table that is used
// only when the plugin passes no opts — and built and dropped one anyway when it
// does. On the canned transport below that table is 2904 B of the ~9100 B a
// fetch costs, a third of the call, paid identically by fetch(url) and
// fetch(url, {}). The siblings get/post/get_many already pass nil.
//
// Budget: ~6200 B/call once the default is not built per call, ~9100 B/call with
// the eager L.NewTable().
func TestNetworkFetch_DoesNotBuildTheOptsDefaultPerCall(t *testing.T) {
	const budgetBytesPerCall = 7500

	L := fetchCannedState(t, fetchCannedRT{})
	fn := networkFetchFn(L)
	url := lua.LString("http://stub/feed")

	for range 20 {
		callLuaFetch(L, fn, url)
	}

	const iters = 500
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range iters {
		callLuaFetch(L, fn, url)
	}
	runtime.ReadMemStats(&after)
	perCall := float64(after.TotalAlloc-before.TotalAlloc) / iters

	var tblBefore, tblAfter runtime.MemStats
	runtime.ReadMemStats(&tblBefore)
	for range iters {
		_ = L.NewTable()
	}
	runtime.ReadMemStats(&tblAfter)
	emptyTable := float64(tblAfter.TotalAlloc-tblBefore.TotalAlloc) / iters
	t.Logf("fetch(url): %.0f B/call; an empty L.NewTable() costs %.0f B/call", perCall, emptyTable)

	if perCall > budgetBytesPerCall {
		t.Errorf("fetch(url) cost %.0f B/call, budget %d B/call: the ~%.0f B opts default "+
			"is still allocated on every call, whether or not the plugin passes opts",
			perCall, budgetBytesPerCall, emptyTable)
	}
}

// fetchRecordingRT records the request the SDK actually sent.
type fetchRecordingRT struct {
	inner fetchCannedRT
	last  *http.Request
}

func (s *fetchRecordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	s.last = req
	return s.inner.RoundTrip(req)
}

// The opts table a call without opts falls back to must stay empty: a plugin
// that passes {method, headers, timeout} must not change what the next call
// without opts sends, and both paths must keep their documented defaults.
func TestNetworkFetch_OptsAreHonouredAndTheFallbackStaysEmpty(t *testing.T) {
	rt := &fetchRecordingRT{inner: fetchCannedRT{}}
	L := fetchCannedState(t, rt)
	fn := networkFetchFn(L)
	url := lua.LString("http://stub/feed")

	opts := L.NewTable()
	opts.RawSetString("method", lua.LString("post"))
	hdrs := L.NewTable()
	hdrs.RawSetString("X-Plugin", lua.LString("v1"))
	opts.RawSetString("headers", hdrs)
	opts.RawSetString("timeout_seconds", lua.LNumber(7))
	L.CallByParam(lua.P{Fn: fn, NRet: 2}, url, opts)
	L.Pop(2)

	if rt.last == nil {
		t.Fatal("no request reached the transport")
	}
	if rt.last.Method != http.MethodPost {
		t.Errorf("fetch with method=\"post\" sent %s, want POST", rt.last.Method)
	}
	if got := rt.last.Header.Get("X-Plugin"); got != "v1" {
		t.Errorf("fetch headers.X-Plugin reached the request as %q, want \"v1\"", got)
	}

	// Same state, same plugin: a call with no opts goes back to the defaults.
	L.CallByParam(lua.P{Fn: fn, NRet: 2}, url)
	L.Pop(2)
	if rt.last.Method != http.MethodGet {
		t.Errorf("fetch(url) after an opts call sent %s, want GET", rt.last.Method)
	}
	if got := rt.last.Header.Get("X-Plugin"); got != "" {
		t.Errorf("fetch(url) after an opts call still sent X-Plugin=%q", got)
	}
	if got := rt.last.Header.Get("User-Agent"); got == "" {
		t.Error("fetch(url) sent no User-Agent: the plugin default is missing")
	}
}
