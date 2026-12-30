package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"mycelium/internal/core"
)

// The pileus-web asset URL is whatever the release's JSON response says
// (browser_download_url), and what it downloads is extracted into
// data/pileus-web. The plugin-source download of the same shape is guarded
// (sourceDial + checkSourceURL); this one used the shared client, whose
// transport is httpDialContext: it never goes through BlockedProxyIP, so a
// response — or the resolution of its host — that points at loopback or the
// cloud metadata address is fetched instead of refused.
func TestPileusWebAssetDownload_RefusesInternalAddresses(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal"))
	}))
	t.Cleanup(srv.Close)

	// Set explicitly: a test whose fake server sits on loopback disables the
	// guard, and that must not hide the failure.
	orig := webAssetDial
	webAssetDial = core.GuardedDialContext(core.CFDialContext)
	t.Cleanup(func() { webAssetDial = orig })

	asset := core.GitHubReleaseAsset{Name: "pileus-web.zip", BrowserDownloadURL: srv.URL + "/asset.zip"}
	dest := filepath.Join(t.TempDir(), "pileus-web")
	err := installPileusWebAsset(asset, dest, "")
	if err == nil {
		t.Fatalf("the archive was downloaded from %s: the pileus-web download has no SSRF guard", srv.URL)
	}
	if !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("install error = %v; want the dialer to refuse the internal address", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "index.html")); err == nil {
		t.Fatal("a build was installed from an internal address")
	}

	// The SHA256SUMS file of the same release goes through fetchSmall.
	if _, err := fetchSmall(srv.URL+"/SHA256SUMS", 64<<10); err == nil {
		t.Fatal("fetchSmall read from an internal address: its client has no SSRF guard")
	} else if !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("fetchSmall error = %v; want the dialer to refuse the internal address", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("the internal server was reached %d time(s); want 0", got)
	}
}
