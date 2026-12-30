package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// resetPileusWebInstall clears the records the update writes and the two
// fixed paths it swaps, before and after a test.
func resetPileusWebInstall(t *testing.T) {
	t.Helper()
	destDir := core.AppPath("data", "pileus-web")
	bakDir := destDir + ".bak"
	os.RemoveAll(destDir)
	os.RemoveAll(bakDir)
	t.Cleanup(func() {
		os.RemoveAll(destDir)
		os.RemoveAll(bakDir)
		_ = managers.Settings.SaveInternal(map[string]any{
			pileusWebInstalledTagKey: "",
			pileusWebHoldTagKey:      "",
		})
	})
}

// startPileusWebReleaseServer serves a fake "releases/latest" for repoSlug
// whose single asset downloads zipBytes. onDownload runs at the start of
// every asset download, so a test can hold or align the installs.
func startPileusWebReleaseServer(t *testing.T, repoSlug, tag string, zipBytes []byte, onDownload func()) string {
	t.Helper()
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+repoSlug+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag,
			"assets": []map[string]any{
				{"name": "pileus-web.zip", "browser_download_url": assetURL, "size": len(zipBytes)},
			},
		})
	})
	mux.HandleFunc("/download/asset", func(w http.ResponseWriter, r *http.Request) {
		if onDownload != nil {
			onDownload()
		}
		_, _ = w.Write(zipBytes)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	assetURL = srv.URL + "/download/asset"
	// The fake server is on loopback: no guard on the download's dialer.
	origDial := webAssetDial
	webAssetDial = nil
	t.Cleanup(func() { webAssetDial = origDial })
	t.Cleanup(core.SetGitHubAPIBaseForTest(srv.URL))
	return assetURL
}

// Two updates in flight at once — the dashboard button while the automatic
// update runs, or two clicks — must not both touch data/pileus-web and its
// single data/pileus-web.bak backup slot: the second answers 409 while the
// first is still installing, like the other dashboard endpoints.
func TestPileusWebUpdate_SecondUpdateWhileInstallingIs409(t *testing.T) {
	setPileusWebRepo(t, "Lotho33/pileus")
	withVersions(t, "1.3.2", "v1.3.2")
	resetPileusWebInstall(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	startPileusWebReleaseServer(t, "Lotho33/pileus", "v2.0.0", buildTestWebZip(t, "<html>new build</html>"),
		func() {
			startedOnce.Do(func() { close(started) })
			<-release
		})

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- callUpdatePileusWebApp(t, map[string]any{}) }()

	<-started // the first update is in flight: it is downloading the asset

	secondStarted := make(chan struct{})
	secondDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		close(secondStarted)
		secondDone <- callUpdatePileusWebApp(t, nil)
	}()
	<-secondStarted // the second update runs while the first still holds the install
	close(release)  // and only then may the first download finish

	rec := <-secondDone
	if rec.Code != http.StatusConflict {
		t.Fatalf("second update while the first is installing: status = %d, body=%s; want 409", rec.Code, rec.Body.String())
	}
	if first := <-firstDone; first.Code != http.StatusOK {
		t.Fatalf("first update: status = %d, body=%s; want 200", first.Code, first.Body.String())
	}
	if _, err := os.Stat(filepath.Join(core.AppPath("data", "pileus-web"), "index.html")); err != nil {
		t.Fatalf("the new build was not installed: %v", err)
	}
}

// The failure the audit reported: two parallel installs renaming the same
// fixed paths. None of them may fail, and the backup of the previous build
// (the only rollback available) must survive.
func TestPileusWebUpdate_ParallelUpdatesNeverFailTheSwap(t *testing.T) {
	setPileusWebRepo(t, "Lotho33/pileus")
	withVersions(t, "1.3.2", "v1.3.2")
	resetPileusWebInstall(t)

	destDir := core.AppPath("data", "pileus-web")
	bakDir := destDir + ".bak"
	peer := make(chan struct{}, 8)
	// Every download waits for a peer download (or a short deadline), so two
	// parallel installs reach the swap at the same moment.
	startPileusWebReleaseServer(t, "Lotho33/pileus", "v2.0.0", buildTestWebZip(t, "<html>new build</html>"),
		func() {
			peer <- struct{}{}
			select {
			case <-peer:
			case <-time.After(30 * time.Millisecond):
			}
		})

	const runs = 40
	failed := 0
	for i := 0; i < runs; i++ {
		os.RemoveAll(destDir)
		os.RemoveAll(bakDir)
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			t.Fatalf("seed destDir: %v", err)
		}
		start := make(chan struct{})
		recs := make([]*httptest.ResponseRecorder, 2)
		var wg sync.WaitGroup
		for k := range recs {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				<-start
				recs[k] = callUpdatePileusWebApp(t, nil)
			}(k)
		}
		close(start)
		wg.Wait()

		for k, rec := range recs {
			if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
				failed++
				t.Errorf("run %d, update %d: status = %d, body=%s; want 200 or 409", i, k, rec.Code, rec.Body.String())
			}
		}
		if _, err := os.Stat(filepath.Join(destDir, "index.html")); err != nil {
			t.Fatalf("run %d: data/pileus-web senza index.html: %v", i, err)
		}
		if _, err := os.Stat(bakDir); err != nil {
			t.Fatalf("run %d: la copia di sicurezza %s è persa: %v", i, bakDir, err)
		}
	}
	if failed > 0 {
		t.Fatalf("%d installazioni parallele su %d sono fallite", failed, runs*2)
	}
}
