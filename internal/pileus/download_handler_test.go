package pileus

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"mycelium/internal/downloads"
	"mycelium/internal/engine"
	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// Playlist fixtures: a master with three variants, two audio renditions and
// one subtitle track over a 15.5 s media playlist (same shape as the
// downloads package's own fixtures).
const dlTestMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Italiano",LANGUAGE="ita",DEFAULT=YES,URI="audio/ita.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Japanese",LANGUAGE="jpn",URI="audio/jpn.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="sub",NAME="Italiano",LANGUAGE="ita",URI="subs/ita.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=854x480,CODECS="avc1.4d401f",AUDIO="aud",SUBTITLES="sub"
480/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,AVERAGE-BANDWIDTH=4000000,RESOLUTION=1920x1080,CODECS="avc1.640028",AUDIO="aud",SUBTITLES="sub"
1080/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720,AUDIO="aud",SUBTITLES="sub"
720/index.m3u8
`

const dlTestMedia = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\ns1.ts\n#EXTINF:6.0,\ns2.ts\n#EXTINF:3.5,\ns3.ts\n#EXT-X-ENDLIST\n"

// dlEnv is a MediaHandler over an in-memory DB and a downloads.Manager whose
// resolver answers from a local httptest server: no network, no ffmpeg, no
// Redis, fully deterministic.
type dlEnv struct {
	h *MediaHandler
}

func setupDownloadEnv(t *testing.T) *dlEnv {
	t.Helper()
	// Init looks ffmpeg up on PATH unless MYCELIUM_FFMPEG is set: pin it so
	// FFmpegAvailable() is true even on machines without ffmpeg.
	t.Setenv("MYCELIUM_FFMPEG", "/fake/ffmpeg")

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1)
	// testProfileSchema (profiles_admin_test.go) backs profileExists; Init adds
	// the dl_* tables on the same DB.
	if _, err := db.Exec(testProfileSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	prevDB := managers.DB
	managers.DB = managers.NewDBManager(db)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			io.WriteString(w, dlTestMaster)
			return
		}
		io.WriteString(w, dlTestMedia)
	}))
	resolve := func(ctx context.Context, pluginID, streamID, owner string) (downloads.Source, error) {
		return downloads.Source{
			URL:   srv.URL + "/master.m3u8",
			IsHLS: true,
			Extra: map[string]string{"download_notice": "ora 1080p"},
		}, nil
	}
	m, err := downloads.Init(t.TempDir(), resolve)
	if err != nil {
		t.Fatalf("downloads.Init: %v", err)
	}
	prevM := downloads.M
	downloads.M = m
	t.Cleanup(func() {
		downloads.M = prevM
		managers.DB = prevDB
		srv.Close()
		db.Close()
	})
	return &dlEnv{h: NewMediaHandler()}
}

// loadDLPlugin installs a throwaway Lua plugin; extra is extra manifest lines
// (download section, direct_stream, …) inserted before entrypoints.
func loadDLPlugin(t *testing.T, id, extra, lua string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: " + id + "\nname: T\npool_size: 1\n" + extra +
		"entrypoints:\n  streams: get_streams\n  resolve: resolve_stream\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(lua), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
		t.Fatalf("LoadPlugin: %v", err)
	}
	t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
}

const dlResolveLua = `
function get_streams(args) return { sources = { { id = "s1" } } } end
function resolve_stream(args)
	return { url = "https://cdn.example/x/playlist.m3u8", headers = { referer = "https://cdn.example" }, extra = {} }
end
`

func deviceCtx(device string) context.Context {
	return context.WithValue(context.Background(), ctxKeyDeviceID{}, device)
}

// ─── requireDownloads ────────────────────────────────────────────────────────

func TestDownloadHandlers_UnavailableWhenMNil(t *testing.T) {
	prev := downloads.M
	downloads.M = nil
	t.Cleanup(func() { downloads.M = prev })
	h := NewMediaHandler()
	ctx := deviceCtx("dev-1")

	calls := []struct {
		name string
		call func() error
	}{
		{"GetDownloadOptions", func() error {
			_, err := h.GetDownloadOptions(ctx, &gen.DownloadOptionsRequest{PluginId: "p", StreamId: "s"})
			return err
		}},
		{"CreateDownload", func() error {
			_, err := h.CreateDownload(ctx, &gen.CreateDownloadRequest{PluginId: "p", StreamId: "s"})
			return err
		}},
		{"CreateDownloads", func() error {
			_, err := h.CreateDownloads(ctx, &gen.CreateDownloadsRequest{PluginId: "p", Items: []*gen.CreateDownloadItem{{StreamId: "s"}}})
			return err
		}},
		{"AckDownloadFetched", func() error { _, err := h.AckDownloadFetched(ctx, &gen.DownloadIdRequest{DownloadId: "d"}); return err }},
		{"ListDownloads", func() error { _, err := h.ListDownloads(ctx, &gen.ListDownloadsRequest{}); return err }},
		{"CancelDownload", func() error { _, err := h.CancelDownload(ctx, &gen.DownloadIdRequest{DownloadId: "d"}); return err }},
		{"DeleteDownload", func() error { _, err := h.DeleteDownload(ctx, &gen.DownloadIdRequest{DownloadId: "d"}); return err }},
	}
	for _, c := range calls {
		if got := status.Code(c.call()); got != codes.Unavailable {
			t.Errorf("%s with downloads.M = nil → %v, want Unavailable", c.name, got)
		}
	}
}

// ─── GetDownloadOptions ──────────────────────────────────────────────────────

func TestGetDownloadOptions_InvalidArgument(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.opts", "download:\n  enabled: true\n", dlResolveLua)
	h := NewMediaHandler()

	if _, err := h.GetDownloadOptions(deviceCtx("dev-1"), &gen.DownloadOptionsRequest{StreamId: "s"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing plugin_id → %v, want InvalidArgument", err)
	}
	if _, err := h.GetDownloadOptions(deviceCtx("dev-1"), &gen.DownloadOptionsRequest{PluginId: "p"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing stream_id → %v, want InvalidArgument", err)
	}
}

func TestGetDownloadOptions_MapsFields(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.opts", "download:\n  enabled: true\n  preferred_hours: 02:00-07:00\n  note: di sera 720p\n", dlResolveLua)
	h := NewMediaHandler()

	resp, err := h.GetDownloadOptions(deviceCtx("dev-1"), &gen.DownloadOptionsRequest{PluginId: "t.dl.opts", StreamId: "s1"})
	if err != nil {
		t.Fatalf("GetDownloadOptions: %v", err)
	}
	if !resp.Available {
		t.Fatalf("Available = false (reason %q), want true", resp.UnavailableReason)
	}
	if resp.DurationSec != 15.5 {
		t.Errorf("DurationSec = %v, want 15.5", resp.DurationSec)
	}
	if len(resp.Variants) != 3 || len(resp.Audio) != 2 || len(resp.Subtitles) != 1 {
		t.Errorf("variants/audio/subtitles = %d/%d/%d, want 3/2/1", len(resp.Variants), len(resp.Audio), len(resp.Subtitles))
	}
	if resp.PluginNote != "di sera 720p" {
		t.Errorf("PluginNote = %q, want the manifest note", resp.PluginNote)
	}
	if resp.PluginNotice != "ora 1080p" {
		t.Errorf("PluginNotice = %q, want the resolver's extra notice", resp.PluginNotice)
	}
	if resp.PreferredHours != "02:00-07:00" || resp.PreferredHoursSource != "plugin" {
		t.Errorf("preferred hours = %q/%q, want 02:00-07:00/plugin", resp.PreferredHours, resp.PreferredHoursSource)
	}
	if resp.UsualMaxHeight != 1080 || resp.QualityBelowUsual {
		t.Errorf("usual = %d below=%v, want 1080 false on a first probe", resp.UsualMaxHeight, resp.QualityBelowUsual)
	}
	if resp.RetentionDays != 7 {
		t.Errorf("RetentionDays = %d, want the 7-day default", resp.RetentionDays)
	}
	if resp.ServerFreeBytes < 0 {
		t.Errorf("ServerFreeBytes = %d, want >= 0", resp.ServerFreeBytes)
	}
	// Variant tracks carry the display fields.
	v := resp.Variants[0]
	if v.Id == "" || v.Height == 0 {
		t.Errorf("variant = %+v, want id and height filled", v)
	}
}

func TestGetDownloadOptions_PluginWithoutDownloadSection(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.nodl", "", dlResolveLua)
	h := NewMediaHandler()

	resp, err := h.GetDownloadOptions(deviceCtx("dev-1"), &gen.DownloadOptionsRequest{PluginId: "t.dl.nodl", StreamId: "s1"})
	if err != nil {
		t.Fatalf("GetDownloadOptions: %v", err)
	}
	if resp.Available || resp.UnavailableReason == "" {
		t.Errorf("Available = %v reason = %q, want unavailable with a reason", resp.Available, resp.UnavailableReason)
	}
}

// ─── Create / List / Cancel / Delete / Ack ───────────────────────────────────

func TestDownloadLifecycle_CreateListAckCancelDelete(t *testing.T) {
	env := setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.life", "download:\n  enabled: true\n", dlResolveLua)
	ctx := deviceCtx("dev-1")

	in, err := env.h.CreateDownload(ctx, &gen.CreateDownloadRequest{
		PluginId: "t.dl.life", StreamId: "s1", MediaId: "m1", Title: "Episodio 1",
		SeasonNumber: 2, EpisodeNumber: 3, EpisodeNumbering: gen.EpisodeNumbering_EPISODE_NUMBERING_SEASONAL,
	})
	if err != nil {
		t.Fatalf("CreateDownload: %v", err)
	}
	if in.DownloadId == "" || in.Status != downloads.StatusQueued || in.Container != "mkv" {
		t.Fatalf("created = %+v, want a queued mkv download", in)
	}
	if in.Title != "Episodio 1" || in.SeasonNumber != 2 || in.EpisodeNumber != 3 ||
		in.EpisodeNumbering != gen.EpisodeNumbering_EPISODE_NUMBERING_SEASONAL {
		t.Errorf("metadata not echoed: %+v", in)
	}
	if in.FileUrl != "" {
		t.Errorf("FileUrl = %q on a queued download, want empty", in.FileUrl)
	}

	list, err := env.h.ListDownloads(ctx, &gen.ListDownloadsRequest{})
	if err != nil {
		t.Fatalf("ListDownloads: %v", err)
	}
	if len(list.Downloads) != 1 || list.Downloads[0].DownloadId != in.DownloadId {
		t.Fatalf("list = %d downloads, want the one created", len(list.Downloads))
	}
	if list.QuotaBytes <= 0 {
		t.Errorf("QuotaBytes = %d, want the configured quota", list.QuotaBytes)
	}

	if _, err := env.h.AckDownloadFetched(ctx, &gen.DownloadIdRequest{DownloadId: in.DownloadId}); err != nil {
		t.Fatalf("AckDownloadFetched: %v", err)
	}
	list, err = env.h.ListDownloads(ctx, &gen.ListDownloadsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !list.Downloads[0].Fetched {
		t.Error("Fetched = false after Ack, want true")
	}

	if _, err := env.h.CancelDownload(ctx, &gen.DownloadIdRequest{DownloadId: in.DownloadId}); err != nil {
		t.Fatalf("CancelDownload: %v", err)
	}
	// Cancelling a finished/canceled job is a no-op success.
	if resp, err := env.h.CancelDownload(ctx, &gen.DownloadIdRequest{DownloadId: in.DownloadId}); err != nil || !resp.Ok {
		t.Fatalf("second CancelDownload = %v, %v; want ok", resp, err)
	}

	if _, err := env.h.CancelDownload(ctx, &gen.DownloadIdRequest{DownloadId: "nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("Cancel of an unknown id → %v, want NotFound", err)
	}

	if _, err := env.h.DeleteDownload(ctx, &gen.DownloadIdRequest{DownloadId: in.DownloadId}); err != nil {
		t.Fatalf("DeleteDownload: %v", err)
	}
	list, err = env.h.ListDownloads(ctx, &gen.ListDownloadsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Downloads) != 0 {
		t.Errorf("list after delete = %d downloads, want 0", len(list.Downloads))
	}
}

func TestCreateDownload_UnavailablePluginIsFailedPrecondition(t *testing.T) {
	env := setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.nodl", "", dlResolveLua)

	_, err := env.h.CreateDownload(deviceCtx("dev-1"), &gen.CreateDownloadRequest{PluginId: "t.dl.nodl", StreamId: "s1"})
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Errorf("Create with a plugin without downloads → %v, want FailedPrecondition", got)
	}
}

func TestCreateDownloads_BatchAndValidation(t *testing.T) {
	env := setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.batch", "download:\n  enabled: true\n", dlResolveLua)
	ctx := deviceCtx("dev-1")

	if _, err := env.h.CreateDownloads(ctx, &gen.CreateDownloadsRequest{PluginId: "t.dl.batch"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty items → %v, want InvalidArgument", err)
	}
	if _, err := env.h.CreateDownloads(ctx, &gen.CreateDownloadsRequest{
		PluginId: "t.dl.batch", Items: []*gen.CreateDownloadItem{{StreamId: ""}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("item without stream_id → %v, want InvalidArgument", err)
	}

	resp, err := env.h.CreateDownloads(ctx, &gen.CreateDownloadsRequest{
		PluginId: "t.dl.batch",
		Items: []*gen.CreateDownloadItem{
			{StreamId: "s1", Title: "Ep 1"},
			{StreamId: "s2", Title: "Ep 2", EpisodeNumber: 2},
		},
	})
	if err != nil {
		t.Fatalf("CreateDownloads: %v", err)
	}
	if len(resp.Downloads) != 2 || resp.Downloads[0].Title != "Ep 1" || resp.Downloads[1].EpisodeNumber != 2 {
		t.Fatalf("batch = %+v, want two downloads with their metadata", resp.Downloads)
	}
	if resp.EstimatedTotalBytes <= 0 {
		t.Errorf("EstimatedTotalBytes = %d, want > 0", resp.EstimatedTotalBytes)
	}
}

// ─── downloadOwner / downloadErr / downloadInfoProto ─────────────────────────

func TestDownloadOwner(t *testing.T) {
	owner, device := downloadOwner(deviceCtx("dev-1"))
	if owner != "dev-1" || device != "dev-1" {
		t.Errorf("device-only owner = %q/%q, want the device twice", owner, device)
	}
	ctx := context.WithValue(deviceCtx("dev-1"), ctxKeyProfileID{}, "prof-1")
	if owner, device := downloadOwner(ctx); owner != "prof-1" || device != "dev-1" {
		t.Errorf("profile owner = %q/%q, want prof-1/dev-1", owner, device)
	}
	if owner, device := downloadOwner(context.Background()); owner != "" || device != "" {
		t.Errorf("empty owner = %q/%q, want empty", owner, device)
	}
}

func TestDownloadErr_Codes(t *testing.T) {
	setupDownloadEnv(t)

	if err := downloadErr(downloads.ErrUnavailable{Reason: "motivo"}); status.Code(err) != codes.FailedPrecondition ||
		status.Convert(err).Message() != "motivo" {
		t.Errorf("ErrUnavailable → %v, want FailedPrecondition with the reason", err)
	}
	_, notFound := downloads.M.Get("dev-1", "nope") // the real errNotFound
	if err := downloadErr(notFound); status.Code(err) != codes.NotFound {
		t.Errorf("not-found → %v, want NotFound", err)
	}
	if err := downloadErr(errors.New("boom")); status.Code(err) != codes.Internal {
		t.Errorf("plain error → %v, want Internal", err)
	}
}

func TestDownloadInfoProto_FileUrlAndContainer(t *testing.T) {
	in := &downloads.Info{
		ID: "d1", PluginID: "p", StreamID: "s", FilePath: "/dl/d1.mkv?sig=x", Container: "mkv",
		Status: downloads.StatusCompleted, Numbering: int32(gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE),
	}
	out := downloadInfoProto(in, "http://srv:8000")
	if out.FileUrl != "http://srv:8000/dl/d1.mkv?sig=x" {
		t.Errorf("FileUrl = %q, want base + FilePath", out.FileUrl)
	}
	if out.Container != "mkv" || out.DownloadId != "d1" || out.EpisodeNumbering != gen.EpisodeNumbering_EPISODE_NUMBERING_ABSOLUTE {
		t.Errorf("info = %+v, want container mkv and the echoed fields", out)
	}
	if got := downloadInfoProto(&downloads.Info{ID: "d2"}, "http://srv:8000"); got.FileUrl != "" {
		t.Errorf("FileUrl = %q without a file, want empty", got.FileUrl)
	}
}

// ─── DownloadResolver ────────────────────────────────────────────────────────

func TestDownloadResolver_UnknownPlugin(t *testing.T) {
	setupDownloadEnv(t)
	if _, err := DownloadResolver(context.Background(), "nope", "s1", ""); status.Code(err) != codes.NotFound {
		t.Errorf("unknown plugin → %v, want NotFound", err)
	}
}

func TestDownloadResolver_DirectStreamBypassesProxy(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.direct", "direct_egress: true\ndirect_stream: true\n", `
function get_streams(args) return { sources = { { id = "s1" } } } end
function resolve_stream(args)
	return { url = "http://up.example/file.mp4", headers = { referer = "https://up.example" } }
end
`)
	src, err := DownloadResolver(context.Background(), "t.dl.direct", "s1", "")
	if err != nil {
		t.Fatalf("DownloadResolver: %v", err)
	}
	if !src.Direct || src.URL != "http://up.example/file.mp4" || src.IsHLS || src.IsLive {
		t.Errorf("direct source = %+v, want the raw upstream URL, Direct, not HLS", src)
	}
	if src.Headers["Referer"] != "https://up.example" {
		t.Errorf("headers = %v, want the canonical Referer kept", src.Headers)
	}
}

func TestDownloadResolver_HLSGoesThroughLoopbackProxy(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.proxy", "", dlResolveLua)

	src, err := DownloadResolver(context.Background(), "t.dl.proxy", "s1", "")
	if err != nil {
		t.Fatalf("DownloadResolver: %v", err)
	}
	if !src.IsHLS || src.Direct {
		t.Fatalf("source = %+v, want proxied HLS", src)
	}
	port := managers.Settings.ServerPort()
	if !strings.HasPrefix(src.URL, "http://127.0.0.1:"+port+"/proxy/playlist.m3u8?") {
		t.Errorf("URL = %q, want the loopback playlist proxy", src.URL)
	}
	if !strings.Contains(src.URL, "sid=") || !strings.Contains(src.URL, "sig=") {
		t.Errorf("URL = %q, want sid and signature", src.URL)
	}
	if strings.Contains(src.URL, "uid=") {
		t.Errorf("URL = %q, want no uid without a profile", src.URL)
	}
}

func TestDownloadResolver_NonHLSUsesSegmentProxy(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.seg", "", `
function get_streams(args) return { sources = { { id = "s1" } } } end
function resolve_stream(args) return { url = "https://cdn.example/file.mp4" } end
`)
	src, err := DownloadResolver(context.Background(), "t.dl.seg", "s1", "")
	if err != nil {
		t.Fatal(err)
	}
	if src.IsHLS || !strings.Contains(src.URL, "/proxy/segment.ts?") {
		t.Errorf("source = %+v url = %q, want the segment proxy", src, src.URL)
	}
}

func TestDownloadResolver_ProfileOwnerGetsProxyUID(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.prof", "", dlResolveLua)
	if _, err := managers.DB.Exec(
		`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES ('prof-1', 'dev-1', 'P')`,
	); err != nil {
		t.Fatal(err)
	}

	src, err := DownloadResolver(context.Background(), "t.dl.prof", "s1", "prof-1")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(src.URL)
	if err != nil {
		t.Fatal(err)
	}
	uid := u.Query().Get("uid")
	if !strings.HasPrefix(uid, "dl-") {
		t.Fatalf("uid = %q, want a dl- session token", uid)
	}
	if pid, ok := managers.ProxyOwners.Profile(uid); !ok || pid != "prof-1" {
		t.Errorf("ProxyOwners[%q] = %q/%v, want prof-1", uid, pid, ok)
	}

	// A device id (no profile) gets no uid.
	src, err = DownloadResolver(context.Background(), "t.dl.prof", "s1", "dev-9")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(src.URL, "uid=") {
		t.Errorf("URL = %q, want no uid for a profile-less device", src.URL)
	}
}

func TestDownloadResolver_PluginErrorIsFailedPrecondition(t *testing.T) {
	setupDownloadEnv(t)
	loadDLPlugin(t, "t.dl.err", "", `
function get_streams(args) return { sources = { { id = "s1" } } } end
function resolve_stream(args) return nil, "Doppiaggio italiano non disponibile" end
`)
	_, err := DownloadResolver(context.Background(), "t.dl.err", "s1", "")
	if st := status.Convert(err); st.Code() != codes.FailedPrecondition || st.Message() != "Doppiaggio italiano non disponibile" {
		t.Errorf("plugin error → %v %q, want FailedPrecondition with the plugin's words", st.Code(), st.Message())
	}
}
