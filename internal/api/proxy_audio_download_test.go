package api

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mycelium/internal/downloads"
	"mycelium/internal/engine"
	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// A song downloaded through the real /proxy is the source's file byte for
// byte, although its middle looks like video to the segment clean-up, and a
// link that expires (403) is resolved again.
func TestAudioDownloadThroughProxy(t *testing.T) {
	setupRangeTest(t)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	prevDB := managers.DB
	managers.DB = managers.NewDBManager(db)
	defer func() { managers.DB = prevDB; db.Close() }()

	dir := filepath.Join(t.TempDir(), "t.song")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: t.song\nname: T\npool_size: 1\ndownload:\n  enabled: true\nexposes:\n  capabilities: [music]\nentrypoints:\n  resolve: resolve_stream\n"
	_ = os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "init.lua"), []byte("function resolve_stream(a) return nil end"), 0o644)
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatal(err)
	}
	defer engine.LuaPlugins.UnloadPlugin("t.song")

	noise := make([]byte, 50000)
	rand.New(rand.NewSource(1)).Read(noise)
	body := append(append(append([]byte{}, noise...), fakeTS(20)...), noise...)
	segment := append([]byte("\x18\x53\x80\x67"), 0x01, 0, 0, 0, 0, byte(len(body)>>16), byte(len(body)>>8), byte(len(body)))
	song := append(append([]byte("\x1a\x45\xdf\xa3\x87\x42\x82\x84webm"), segment...), body...)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "audio/webm")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(song))
	}))
	defer upstream.Close()
	srv := proxyServer(t)

	var resolves atomic.Int32
	m, err := downloads.Init(t.TempDir(), func(context.Context, string, string, string) (downloads.Source, error) {
		link := "/new"
		if resolves.Add(1) == 2 { // 1 = options, 2 = the job
			link = "/old"
		}
		return downloads.Source{URL: proxied(srv, fmt.Sprintf("%s%s", upstream.URL, link))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	downloads.SetSignKey([]byte("k"))
	defer downloads.SetSignKey(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in, err := m.Create(ctx, downloads.CreateRequest{Owner: "p", PluginID: "t.song", ItemMeta: downloads.ItemMeta{StreamID: "s"}})
	if err != nil {
		t.Fatal(err)
	}
	m.Start(ctx)
	for deadline := time.Now().Add(40 * time.Second); in.Status != downloads.StatusCompleted; in, _ = m.Get("p", in.ID) {
		if time.Now().After(deadline) || in.Status == downloads.StatusFailed {
			t.Fatalf("%+v", in)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if resolves.Load() != 3 {
		t.Errorf("%d resolves, want 3", resolves.Load())
	}

	prevM := downloads.M
	downloads.M = m
	defer func() { downloads.M = prevM }()
	mux := http.NewServeMux()
	RegisterDownloadRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, in.FilePath, nil))
	if in.Container != "webm" || !strings.HasPrefix(in.FilePath, "/downloads/file.webm?") ||
		rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/webm" || !bytes.Equal(rec.Body.Bytes(), song) {
		t.Fatalf("%+v → %d %v, %d bytes of %d", in, rec.Code, rec.Header(), rec.Body.Len(), len(song))
	}
}
