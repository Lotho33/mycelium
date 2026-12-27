package engine

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// A plugin fetches APIs and feeds with mycelium.network.fetch, and only the
// body and the error of the response ever reach Lua. Going through the same
// resp_table as get/post made fetch build a headers table — one LString per
// response header — that is then read twice and dropped, so a single fetch
// scaled with the header count of a response that carries dozens of headers.
//
// The measured region uses a canned transport whose response headers are built
// once, outside it: what a fetch costs then depends only on the code under
// test, not on the transport parsing the headers.
type fetchCannedRT struct {
	hdrs http.Header
	err  error
}

func (s fetchCannedRT) RoundTrip(*http.Request) (*http.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     s.hdrs,
		Body:       io.NopCloser(strings.NewReader("the body")),
	}, nil
}

// cannedResponseHeaders builds n response headers with a realistic shape.
func cannedResponseHeaders(n int) http.Header {
	h := http.Header{}
	for i := 0; i < n; i++ {
		h["X-H"+strconv.Itoa(i)] = []string{"value-" + strconv.Itoa(i)}
	}
	return h
}

func fetchCannedState(t *testing.T, rt http.RoundTripper) *lua.LState {
	t.Helper()
	L := lua.NewState()
	t.Cleanup(L.Close)
	opts := SDKOpts{PluginID: "fetch-headers", HTTPClient: &http.Client{Transport: rt}}
	scope := &callScope{}
	m := L.NewTable()
	m.RawSetString("network", buildNetworkModule(L, opts, scope))
	L.SetGlobal("mycelium", m)
	return L
}

// networkFetchFn is the mycelium.network.fetch function of a canned state.
func networkFetchFn(L *lua.LState) lua.LValue {
	return L.GetGlobal("mycelium").(*lua.LTable).RawGetString("network").(*lua.LTable).RawGetString("fetch")
}

func callLuaFetch(L *lua.LState, fn lua.LValue, url lua.LString) {
	L.CallByParam(lua.P{Fn: fn, NRet: 2}, url)
	L.Pop(2)
}

// The cost of a fetch must not depend on how many headers the response carries:
// the headers table is built for get/post, which hand it to the plugin, and
// thrown away by fetch.
func TestNetworkFetch_DoesNotBuildTheHeaderTableItDiscards(t *testing.T) {
	const headerCount = 40 // a real API or feed response carries dozens

	url := lua.LString("http://stub/feed")
	heavy := fetchCannedState(t, fetchCannedRT{hdrs: cannedResponseHeaders(headerCount)})
	plain := fetchCannedState(t, fetchCannedRT{})
	heavyFn, plainFn := networkFetchFn(heavy), networkFetchFn(plain)

	for range 5 {
		callLuaFetch(heavy, heavyFn, url)
		callLuaFetch(plain, plainFn, url)
	}
	withHeaders := testing.AllocsPerRun(100, func() { callLuaFetch(heavy, heavyFn, url) })
	without := testing.AllocsPerRun(100, func() { callLuaFetch(plain, plainFn, url) })
	t.Logf("fetch of a %d-header response: %.0f allocs/call, of a header-less one: %.0f", headerCount, withHeaders, without)

	// What is left is the request itself and the body; anything per header
	// means the resp_table is still being built.
	if d := withHeaders - without; d > 20 {
		t.Errorf("fetching a %d-header response cost %.0f allocs/call more than a header-less one (%.0f vs %.0f): "+
			"network.fetch is still building the headers table it throws away", headerCount, d, withHeaders, without)
	}
}

// The body/error contract of fetch is unchanged: body plus nil error on a
// response, empty body plus the error string on a transport failure.
func TestNetworkFetch_StillReturnsBodyAndError(t *testing.T) {
	t.Run("response", func(t *testing.T) {
		L := fetchCannedState(t, fetchCannedRT{hdrs: cannedResponseHeaders(3)})
		L.CallByParam(lua.P{Fn: networkFetchFn(L), NRet: 2}, lua.LString("http://stub/feed"))
		defer L.Pop(2)

		body, ok := L.Get(-2).(lua.LString)
		if !ok || string(body) != "the body" {
			t.Errorf("fetch body = %#v, want \"the body\"", L.Get(-2))
		}
		if _, ok := L.Get(-1).(*lua.LNilType); !ok {
			t.Errorf("fetch error = %#v, want nil", L.Get(-1))
		}
	})

	t.Run("transport error", func(t *testing.T) {
		L := fetchCannedState(t, fetchCannedRT{err: errors.New("dial boom")})
		opts := L.NewTable()
		// POST: a GET would be retried, and the test would sit in its backoff.
		opts.RawSetString("method", lua.LString("POST"))
		L.CallByParam(lua.P{Fn: networkFetchFn(L), NRet: 2}, lua.LString("http://stub/feed"), opts)
		defer L.Pop(2)

		if body := L.Get(-2); body != lua.LString("") {
			t.Errorf("fetch body on error = %#v, want \"\"", body)
		}
		err, ok := L.Get(-1).(lua.LString)
		if !ok || !strings.Contains(string(err), "dial boom") {
			t.Errorf("fetch error = %#v, want a string carrying the transport error", L.Get(-1))
		}
	})
}

// get/post are the ones that expose the response headers, so they must keep
// building the table.
func TestNetworkGet_StillExposesResponseHeaders(t *testing.T) {
	L := fetchCannedState(t, fetchCannedRT{hdrs: http.Header{
		"X-Api":      []string{"v1"},
		"Set-Cookie": []string{"a=1", "b=2"},
	}})
	net := L.GetGlobal("mycelium").(*lua.LTable).RawGetString("network").(*lua.LTable)
	L.CallByParam(lua.P{Fn: net.RawGetString("get"), NRet: 1}, lua.LString("http://stub/feed"))
	defer L.Pop(1)

	res, ok := L.Get(-1).(*lua.LTable)
	if !ok {
		t.Fatalf("get returned %T, want a resp_table", L.Get(-1))
	}
	hdrs, ok := res.RawGetString("headers").(*lua.LTable)
	if !ok {
		t.Fatal("the resp_table has no headers table")
	}
	if got := hdrs.RawGetString("X-Api"); got != lua.LString("v1") {
		t.Errorf("headers.X-Api = %#v, want \"v1\"", got)
	}
	// Multiple values of one header are joined with \n so Lua can split them.
	if got := hdrs.RawGetString("Set-Cookie"); got != lua.LString("a=1\nb=2") {
		t.Errorf("headers.Set-Cookie = %#v, want \"a=1\\nb=2\"", got)
	}
	// LTable.Len() only walks the array part, so the entries are counted here.
	n := 0
	hdrs.ForEach(func(lua.LValue, lua.LValue) { n++ })
	if n != 2 {
		t.Errorf("the headers table holds %d entries, want 2", n)
	}
}
