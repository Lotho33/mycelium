package downloads

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The plugin's headers must stay on the source's host across redirects too:
// net/http copies every non-sensitive header onto a new host (and all of
// them, sensitive included, within the same domain), so a redirect hop (CDN,
// open redirect, compromised upstream) would receive the plugin's
// credentials. TestSourceAccess_HeadersOnlyToSourceHost only covers direct
// requests.
func TestSourceAccess_HeadersStayOnSourceHostThroughRedirect(t *testing.T) {
	var target string
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Token")+"/"+r.Header.Get("Cookie"))
		if r.URL.Path == "/master.m3u8" {
			http.Redirect(w, r, target+"/playlist.m3u8", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	defer srv.Close()
	// Same server, different hostname: a cross-host redirect.
	target = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	m := &Manager{direct: srv.Client()}
	a := accessFor(Source{Direct: true, URL: srv.URL + "/master.m3u8", Headers: map[string]string{"X-Token": "plugin-credential", "Cookie": "session=abc"}})
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/master.m3u8", nil)
	resp, err := m.do(req, a)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the redirect", resp.StatusCode)
	}
	// The first hop is the source itself and gets the headers; the redirect
	// target is another host and must get none.
	if len(got) != 2 || got[0] != "plugin-credential/session=abc" || got[1] != "/" {
		t.Fatalf("credentials per hop = %q, want [plugin-credential/session=abc \"/\"]", got)
	}
}
