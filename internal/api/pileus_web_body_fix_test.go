package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
)

// callUpdatePileusWebAppRaw posts raw verbatim as the request body: the
// malformed bodies the endpoint must reject cannot be built with json.Marshal.
func callUpdatePileusWebAppRaw(t *testing.T, raw string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/pileus-web/update", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	updatePileusWebApp(rec, req)
	return rec
}

// A malformed body must not be read as an empty one. An empty body means
// "latest release, force=false": a request whose JSON is truncated, or whose
// fields have the wrong type, would then install the newest build instead of
// the one asked for — a rollback undone with a 200 and no error — and would
// drop force, applying the compatibility gate as if it hadn't been asked for.
func TestUpdatePileusWebApp_MalformedBodyIsRejected(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"tag troncato", `{"tag": "v1.2.3"`},
		{"tag non stringa", `{"tag": 123}`},
		{"force troncato", `{"force": true`},
		{"force non booleano", `{"force": "sì"}`},
		{"testo casuale", `non-json`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setPileusWebRepo(t, "Lotho33/pileus")
			withVersions(t, "1.3.2", "v1.3.2") // up to date: no gate, no force needed
			resetPileusWebInstall(t)
			// The newest release is the one a rollback would have to avoid.
			startFakeGitHubRelease(t, "Lotho33/pileus", "v2.0.0", buildTestWebZip(t, "<html>latest build</html>"))
			destDir := core.AppPath("data", "pileus-web")

			rec := callUpdatePileusWebAppRaw(t, c.raw)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body=%s; want 400", rec.Code, rec.Body.String())
			}
			var d struct {
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
				t.Fatalf("decode response: %v (body=%s)", err, rec.Body.String())
			}
			if d.Detail == "" {
				t.Fatalf("400 without a detail message: %s", rec.Body.String())
			}
			if _, err := os.Stat(filepath.Join(destDir, "index.html")); err == nil {
				t.Fatalf("a build was installed from a malformed body: %s", rec.Body.String())
			}
		})
	}
}

// The documented "no body" case must survive: absent, empty or whitespace-only
// bodies still mean the latest release with force=false, and {} the same.
func TestUpdatePileusWebApp_EmptyBodyStillMeansLatest(t *testing.T) {
	setPileusWebRepo(t, "Lotho33/pileus")
	withVersions(t, "1.3.2", "v1.3.2")
	resetPileusWebInstall(t)
	startFakeGitHubRelease(t, "Lotho33/pileus", "v2.0.0", buildTestWebZip(t, "<html>latest build</html>"))

	for _, raw := range []string{"", "   ", "{}"} {
		rec := callUpdatePileusWebAppRaw(t, raw)
		if rec.Code != http.StatusOK {
			t.Fatalf("body %q: status = %d, body=%s; want 200", raw, rec.Code, rec.Body.String())
		}
		var d struct {
			OK      bool   `json:"ok"`
			Version string `json:"version"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatalf("body %q: decode response: %v (body=%s)", raw, err, rec.Body.String())
		}
		if !d.OK || d.Version != "v2.0.0" {
			t.Fatalf("body %q: ok=%v version=%q; want ok=true version=v2.0.0", raw, d.OK, d.Version)
		}
	}
}
