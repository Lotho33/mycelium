package core

import (
	"net/url"
	"strings"
	"testing"
)

// proxyFixQuery is the signed param set of a playlist URL: every security-
// relevant param present, xsub (external subtitles) included.
func proxyFixQuery(xsub string) url.Values {
	q := url.Values{}
	q.Set("data", "aHR0cHM")
	q.Set("origin", "aHR0cA")
	q.Set("cookies", "Yz1k")
	q.Set("xhdr", "aGVhZGVy")
	q.Set("vpn", "1")
	q.Set("egr", "warp")
	q.Set("sid", "c2lk")
	q.Set("uid", "revoked-sess")
	if xsub != "" {
		q.Set("xsub", xsub)
	}
	return q
}

// signedQueryOf signs base with AppendProxySig and returns the decoded query
// it was signed with (params + exp + sig).
func signedQueryOf(t *testing.T, base url.Values) url.Values {
	t.Helper()
	u, err := url.Parse("http://h/proxy/playlist.m3u8?" + base.Encode())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	signed := AppendProxySig(u.String())
	su, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed: %v", err)
	}
	return su.Query()
}

// A '\n' inside a signed param must not shift the field boundaries of the
// canonical signed string: dropping xsub and appending "\nxsub=<x>" to uid has
// to be a different signature input, otherwise one signed URL verifies under a
// second uid (revoked-device and playback-lease checks miss on the polluted
// token).
func TestProxySign_XsubNewlineSmuggling(t *testing.T) {
	SetProxySignKey([]byte("proxy-sign-fix-test"))
	defer SetProxySignKey(nil)

	x := EncodeExtSubs([]ExtSubtitle{{URL: "https://s/it.srt", Lang: "it"}})
	q := signedQueryOf(t, proxyFixQuery(x))
	if !VerifyProxyURL("playlist.m3u8", q) {
		t.Fatal("the URL as signed does not verify — test would prove nothing")
	}

	smuggled := url.Values{}
	for k, vs := range q {
		if k == "xsub" {
			continue
		}
		smuggled[k] = append([]string(nil), vs...)
	}
	smuggled.Set("uid", "revoked-sess\nxsub="+x)
	if VerifyProxyURL("playlist.m3u8", smuggled) {
		t.Fatal("uid + embedded \"\\nxsub=…\" (xsub dropped) kept the signature valid")
	}
}

// Same boundary shift the other way: folding vpn into xhdr and sliding the
// tail one param over leaves the canonical input identical while the query the
// handlers read says vpn != "1" — the egress VPN pin is bypassed.
func TestProxySign_XhdrNewlineShiftBypassesEgressPin(t *testing.T) {
	SetProxySignKey([]byte("proxy-sign-fix-test"))
	defer SetProxySignKey(nil)

	x := EncodeExtSubs([]ExtSubtitle{{URL: "https://s/it.srt", Lang: "it"}})
	q := signedQueryOf(t, proxyFixQuery(x))
	if !VerifyProxyURL("playlist.m3u8", q) {
		t.Fatal("the URL as signed does not verify — test would prove nothing")
	}
	if q.Get("vpn") != "1" {
		t.Fatalf("baseline vpn = %q, want \"1\"", q.Get("vpn"))
	}

	smuggled := url.Values{}
	for k, vs := range q {
		if k == "xsub" {
			continue
		}
		smuggled[k] = append([]string(nil), vs...)
	}
	smuggled.Set("xhdr", "aGVhZGVy\n1")
	smuggled.Set("vpn", "warp")
	smuggled.Set("egr", "c2lk")
	smuggled.Set("sid", "revoked-sess")
	smuggled.Set("uid", "xsub="+x)
	if VerifyProxyURL("playlist.m3u8", smuggled) {
		t.Fatal("params shifted across an embedded \"\\n\" kept the signature valid")
	}
	if smuggled.Get("vpn") == "1" {
		t.Fatal("test setup lost the vpn != \"1\" property")
	}
}

// The playlist rewriter's signer (NewProxySigner + Sign) must produce the same
// signature VerifyProxyURL computes, on the same param set: the two canonical
// encodings must not drift.
func TestProxySignerAgreesWithVerifyProxyURL(t *testing.T) {
	SetProxySignKey([]byte("proxy-sign-fix-test"))
	defer SetProxySignKey(nil)

	x := EncodeExtSubs([]ExtSubtitle{{URL: "https://s/it.srt", Lang: "it"}})
	base := proxyFixQuery(x)
	static := "origin=" + base.Get("origin") + "&cookies=" + base.Get("cookies") +
		"&xhdr=" + base.Get("xhdr") + "&vpn=" + base.Get("vpn") + "&egr=" + base.Get("egr") +
		"&sid=" + base.Get("sid") + "&uid=" + base.Get("uid") + "&xsub=" + x

	sigs := []*ProxySigner{NewProxySigner(static), NewProxySigner(static + "&sid=c2lk")}
	endpoints := []string{"playlist.m3u8", "segment.ts"}
	datas := []string{"aHR0cHM", "ZWZmZ2hob"}
	for _, s := range sigs {
		for _, ep := range endpoints {
			for _, data := range datas {
				pair := s.Sign(ep, data)
				q := url.Values{}
				for k, vs := range base {
					q[k] = append([]string(nil), vs...)
				}
				q.Set("data", data)
				for _, kv := range splitPair(pair) {
					q.Set(kv[0], kv[1])
				}
				if !VerifyProxyURL(ep, q) {
					t.Fatalf("URL signed by ProxySigner for %s/%s rejected by VerifyProxyURL", ep, data)
				}
			}
		}
	}
}

// splitPair parses "&exp=123&sig=abc" into its params.
func splitPair(pair string) [][2]string {
	q, err := url.ParseQuery(strings.TrimPrefix(pair, "&"))
	if err != nil {
		panic(err)
	}
	var out [][2]string
	for k, vs := range q {
		out = append(out, [2]string{k, vs[0]})
	}
	return out
}
