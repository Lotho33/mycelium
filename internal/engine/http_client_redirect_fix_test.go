package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// redirectHop is what the last hop of a redirect chain received. The plugin's
// POST is meant to survive a redirect that stays on its own host; it must not
// survive one that leaves the host, because the Location is chosen by the
// upstream (or by whoever answers that API), not by the plugin.
type redirectHop struct {
	method, path, body, auth, cookie, contentType string
}

func recordHop(dst *redirectHop, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	*dst = redirectHop{
		method:      r.Method,
		path:        r.URL.Path,
		body:        string(body),
		auth:        r.Header.Get("Authorization"),
		cookie:      r.Header.Get("Cookie"),
		contentType: r.Header.Get("Content-Type"),
	}
}

// postWithSecrets sends the kind of request a plugin sends to an API it was
// configured against: a JSON body and two credential headers.
func postWithSecrets(t *testing.T, client *http.Client, url string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"token":"SECRET"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer SECRET")
	req.Header.Set("Cookie", "session=SECRET")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
}

// TestPreservePOSTOnRedirectDoesNotReplayToAnotherHost: a plugin POST whose
// upstream answers 302 to a different host must not ship its body and its
// credentials there. net/http's default downgrades 301/302/303 to a bodyless
// GET, so the override is the only reason they arrive; the redirect target is
// also a destination the SSRF guard never evaluates, since it only sees the
// dial of the first request.
func TestPreservePOSTOnRedirectDoesNotReplayToAnotherHost(t *testing.T) {
	var got redirectHop
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recordHop(&got, r)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/track", http.StatusFound)
	}))
	defer redirector.Close()

	// Control: the same 302 under net/http's default CheckRedirect.
	postWithSecrets(t, &http.Client{}, redirector.URL+"/api")
	control := got

	postWithSecrets(t, &http.Client{CheckRedirect: preservePOSTOnRedirect}, redirector.URL+"/api")
	prod := got

	t.Logf("control (default CheckRedirect): %s body=%q auth=%q cookie=%q ct=%q",
		control.method, control.body, control.auth, control.cookie, control.contentType)
	t.Logf("production (preservePOSTOnRedirect): %s body=%q auth=%q cookie=%q ct=%q",
		prod.method, prod.body, prod.auth, prod.cookie, prod.contentType)

	if control.method != http.MethodGet || control.body != "" {
		t.Fatalf("control: %s with body %q, want net/http's default GET without body (fixture drift)",
			control.method, control.body)
	}
	if prod.method != http.MethodGet {
		t.Errorf("the redirect target saw %s, want GET: a 3xx to another host must be left to the default downgrade",
			prod.method)
	}
	if prod.body != "" {
		t.Errorf("the POST body was replayed to the redirect target's host: %q", prod.body)
	}
	if prod.auth != "" {
		t.Errorf("Authorization was replayed to the redirect target's host: %q", prod.auth)
	}
	if prod.cookie != "" {
		t.Errorf("Cookie was replayed to the redirect target's host: %q", prod.cookie)
	}
	if prod.path != "/track" {
		t.Errorf("final path = %q, want /track: the redirect must still be followed", prod.path)
	}
}

// TestPreservePOSTOnRedirectStillReplaysOnSameHost locks the behaviour the
// override exists for: an API-style POST the upstream redirects within its own
// host keeps its method, body and Content-Type.
func TestPreservePOSTOnRedirectStillReplaysOnSameHost(t *testing.T) {
	var got redirectHop
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/track") {
			recordHop(&got, r)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "http://"+r.Host+"/track", http.StatusFound)
	}))
	defer srv.Close()

	postWithSecrets(t, &http.Client{CheckRedirect: preservePOSTOnRedirect}, srv.URL+"/api")

	if got.method != http.MethodPost || got.body != `{"token":"SECRET"}` || got.contentType != "application/json" {
		t.Fatalf("same-host redirect: %s body=%q ct=%q, want the POST replayed unchanged",
			got.method, got.body, got.contentType)
	}
}

// TestPreservePOSTOnRedirectWholeChain: once any hop has left the first host,
// nothing after it gets the method, body or credentials back, whether the chain
// stays on the new host or returns to the first one. A chain that never leaves
// keeps the POST at every hop.
func TestPreservePOSTOnRedirectWholeChain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hops  string // host of each redirect target, in order
		plain bool   // the last hop must get net/http's bodyless GET
	}{
		{"A-B-B", "BB", true},
		{"A-B-A", "BA", true},
		{"A-A-B-B", "ABB", true},
		{"A-A-A", "AA", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []redirectHop
			var urls = map[byte]string{}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var hop redirectHop
				recordHop(&hop, r)
				got = append(got, hop)
				if n := len(got) - 1; n < len(tc.hops) {
					http.Redirect(w, r, urls[tc.hops[n]]+"/hop", http.StatusFound)
				}
			})
			a, b := httptest.NewServer(handler), httptest.NewServer(handler)
			defer a.Close()
			defer b.Close()
			urls['A'], urls['B'] = a.URL, b.URL

			postWithSecrets(t, &http.Client{CheckRedirect: preservePOSTOnRedirect}, a.URL+"/api")

			if len(got) != len(tc.hops)+1 {
				t.Fatalf("%d requests, want %d: every redirect must still be followed", len(got), len(tc.hops)+1)
			}
			last := got[len(got)-1]
			if tc.plain {
				if last.method != http.MethodGet || last.body != "" || last.auth != "" || last.cookie != "" {
					t.Fatalf("last hop got %s body=%q auth=%q cookie=%q, want a bare GET", last.method, last.body, last.auth, last.cookie)
				}
				return
			}
			if last.method != http.MethodPost || last.body != `{"token":"SECRET"}` {
				t.Fatalf("last hop got %s body=%q, want the POST replayed", last.method, last.body)
			}
		})
	}
}
