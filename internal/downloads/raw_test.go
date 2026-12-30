package downloads

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// ─── sample files ────────────────────────────────────────────────────────────

func noise(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func be32(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }

func cat(parts ...any) []byte {
	var out []byte
	for _, p := range parts {
		switch v := p.(type) {
		case string:
			out = append(out, v...)
		case []byte:
			out = append(out, v...)
		}
	}
	return out
}

func box(typ string, body ...any) []byte {
	b := cat(body...)
	return cat(be32(len(b)+8), typ, b)
}

// element is an EBML element with an 8-byte size.
func element(id string, body ...any) []byte {
	b := cat(body...)
	size := binary.BigEndian.AppendUint64(nil, uint64(len(b))|1<<56)
	return cat(id, size, b)
}

func webmFile(payload int) []byte {
	return cat(
		element("\x1a\x45\xdf\xa3", element("\x42\x82", "webm")),
		element("\x18\x53\x80\x67",
			element("\x15\x49\xa9\x66",
				element("\x2a\xd7\xb1", "\x0f\x42\x40"),
				element("\x44\x89", binary.BigEndian.AppendUint64(nil, math.Float64bits(200_000)))),
			element("\x16\x54\xae\x6b", element("\x86", "A_OPUS")),
			element("\x1f\x43\xb6\x75", noise(1, payload))))
}

func m4aFile(brand, handler string, payload int) []byte {
	mvhd := cat(be32(0), be32(0), be32(0), be32(1000), be32(200_000), make([]byte, 80))
	return cat(box("ftyp", brand, be32(0), "isom"),
		box("moov", box("mvhd", mvhd), box("trak", box("hdlr", be32(0), be32(0), handler), "mp4a")),
		box("mdat", noise(2, payload)))
}

func mp3File(frames int) []byte {
	frame := make([]byte, 417) // 128 kbps, 44.1 kHz
	copy(frame, "\xff\xfb\x90\x00")
	id3 := cat("ID3\x04\x00\x00\x00\x00\x00\x20", make([]byte, 32))
	return cat(id3, bytes.Repeat(frame, frames))
}

func oggFile() []byte {
	page := func(flags byte, granule uint64, body []byte) []byte {
		segs := bytes.Repeat([]byte{255}, len(body)/255)
		segs = append(segs, byte(len(body)%255))
		return cat("OggS\x00", []byte{flags}, binary.LittleEndian.AppendUint64(nil, granule),
			make([]byte, 12), []byte{byte(len(segs))}, segs, body)
	}
	return cat(page(2, 0, []byte("OpusHead\x01\x02")), page(0, 0, noise(3, 9000)), page(4, 48000*200, noise(4, 9000)))
}

func flacFile() []byte {
	info := make([]byte, 34)
	binary.BigEndian.PutUint64(info[10:], 44100<<44|44100*200)
	return cat("fLaC\x80\x00\x00\x22", info, noise(5, 20000))
}

func wavFile() []byte {
	data := make([]byte, 176400)
	fmtc := cat("\x01\x00\x02\x00", binary.LittleEndian.AppendUint32(nil, 44100), binary.LittleEndian.AppendUint32(nil, 176400), "\x04\x00\x10\x00")
	le := func(n int) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(n)) }
	return cat("RIFF", le(36+len(data)), "WAVEfmt ", le(16), fmtc, "data", le(len(data)), data)
}

func aacFile() []byte {
	frame := make([]byte, 200)
	copy(frame, []byte{0xFF, 0xF1, 0x50, 0x80, 200 >> 3, 200 & 7 << 5, 0xFC})
	return bytes.Repeat(frame, 200)
}

func TestInspectAudio(t *testing.T) {
	cases := []struct {
		name, container, codec string
		data                   []byte
		dur                    float64
		verified               bool
	}{
		{"webm", "webm", "Opus", webmFile(90000), 200, true},
		{"m4a", "m4a", "AAC", m4aFile("dash", "soun", 90000), 200, true},
		{"m4a with chapter pictures", "m4a", "AAC", m4aFile("M4A ", "vide", 90000), 200, true},
		{"video podcast", "mp4", "AAC", m4aFile("isom", "vide", 90000), 200, true},
		{"mp3", "mp3", "", mp3File(1000), 26.1, false},
		{"mp3 without tag", "mp3", "", mp3File(1000)[42:], 26.1, false},
		{"ogg", "ogg", "Opus", oggFile(), 200, true},
		{"flac", "flac", "", flacFile(), 200, false},
		{"wav", "wav", "", wavFile(), 1, true},
		{"aac", "aac", "", aacFile(), 0, false},
		{"page", "", "", []byte("<html><body>nope</body></html>"), 0, false},
		{"noise", "", "", append([]byte{0}, noise(9, 4000)...), 0, false},
	}
	for _, c := range cases {
		n := int64(len(c.data))
		a := inspectAudio(bytes.NewReader(c.data), n, n)
		if a.Container != c.container || a.Codec != c.codec || math.Abs(a.Duration-c.dur) > 0.1 || a.Truncated || a.Verified != c.verified {
			t.Errorf("%s: %+v", c.name, a)
		}
		if c.container != "" && containerTypes[a.Container] == "" {
			t.Errorf("%s: no Content-Type for %q", c.name, a.Container)
		}
		if !c.verified {
			continue
		}
		cut := n * 2 / 3
		if a := inspectAudio(bytes.NewReader(c.data[:cut]), cut, cut); a.Verified || (c.name != "wav" && !a.Truncated) {
			t.Errorf("%s cut: %+v", c.name, a)
		}
		// Only the head at hand: no verdict on the rest.
		if a := inspectAudio(bytes.NewReader(c.data[:4096]), 4096, n); a.Container != c.container || a.Truncated || a.Verified {
			t.Errorf("%s head: %+v", c.name, a)
		}
	}
	// Anything at all must be survived.
	for _, c := range cases {
		for cut := 0; cut < min(len(c.data), 400); cut++ {
			inspectAudio(bytes.NewReader(c.data[:cut]), int64(cut), int64(cut))
		}
		for seed := int64(0); seed < 200; seed++ {
			bad := bytes.Clone(c.data[:min(len(c.data), 2000)])
			copy(bad[4+int(seed)%16:], noise(seed, 12))
			inspectAudio(bytes.NewReader(bad), int64(len(bad)), int64(len(bad)))
		}
	}
}

// ─── fake source ─────────────────────────────────────────────────────────────

// audioSource is an upstream with the habits under test.
type audioSource struct {
	mu       sync.Mutex
	files    map[string][]byte // stream id → content
	noRange  bool
	noLength bool
	cutAfter int              // each answer breaks off after this many bytes
	cuts     int              // how many answers still break off
	deadAt   map[string]int64 // link → refuses ranges starting from here on
	redirect bool
	hits     []string // "path range"
	resolves []string // stream ids
	srv      *httptest.Server
}

func (s *audioSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hits = append(s.hits, r.URL.Path+" "+r.Header.Get("Range"))
	link := strings.TrimPrefix(r.URL.Path, "/") // "<stream>/<n>"
	if s.redirect {
		if rest, ok := strings.CutPrefix(link, "cdn/"); ok {
			link = rest
		} else {
			http.Redirect(w, r, s.srv.URL+"/cdn/"+link, http.StatusFound)
			return
		}
	}
	data := s.files[strings.SplitN(link, "/", 2)[0]]
	if data == nil {
		http.Error(w, "gone", http.StatusGone)
		return
	}
	from, to, status := int64(0), int64(len(data))-1, http.StatusOK
	if !s.noRange {
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err == nil {
			to, status = min(to, int64(len(data))-1), http.StatusPartialContent
		}
	}
	if at, ok := s.deadAt[link]; ok && to >= at {
		http.Error(w, "expired", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream") // never to be trusted
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
	}
	body := data[from : to+1]
	if !s.noLength {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(status)
	if s.cutAfter > 0 && s.cuts > 0 && len(body) > s.cutAfter {
		s.cuts--
		w.Write(body[:s.cutAfter])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.Write(body)
}

func (s *audioSource) log() (hits, resolves []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...), append([]string(nil), s.resolves...)
}

// newAudioEnv is newEnv with the real job body, a music plugin and s as its
// source; every resolve gives a new link.
func newAudioEnv(t *testing.T, s *audioSource) *env {
	t.Helper()
	e := newEnv(t)
	s.srv = httptest.NewServer(s)
	e.m.runJob = e.m.runBlob
	e.m.ffmpeg = ""             // none of this needs it
	e.m.direct = s.srv.Client() // the real one refuses loopback
	e.m.resolve = func(ctx context.Context, pluginID, streamID, owner string) (Source, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.resolves = append(s.resolves, streamID)
		if s.files[streamID] == nil {
			return Source{}, errors.New("Brano non disponibile")
		}
		return Source{Direct: true, URL: fmt.Sprintf("%s/%s/%d", s.srv.URL, streamID, len(s.resolves))}, nil
	}
	prevCfg, prevAudio, prevVideo := pluginDownloadConfig, isAudioPlugin, videoStreamingActive
	pluginDownloadConfig = func(string) engine.LuaManifestDownload { return engine.LuaManifestDownload{Enabled: true} }
	isAudioPlugin = func(id string) bool { return id == "music" }
	videoStreamingActive = func() bool { return false }
	prevChunk, prevGap, prevBackoff := rawChunk, rawGap, rawBackoff
	rawChunk, rawGap, rawBackoff = 32<<10, 0, time.Millisecond
	t.Cleanup(func() {
		e.waitIdle(t)
		s.srv.Close()
		pluginDownloadConfig, isAudioPlugin, videoStreamingActive = prevCfg, prevAudio, prevVideo
		rawChunk, rawGap, rawBackoff = prevChunk, prevGap, prevBackoff
	})
	return e
}

func (e *env) song(t *testing.T, id string) *Info {
	t.Helper()
	return e.create(t, "p", func(r *CreateRequest) {
		r.PluginID, r.StreamID, r.MediaID, r.Title = "music", id, id, "Brano"
	})
}

// content fetches a completed download the way a device does.
func (e *env) content(t *testing.T, in *Info) (http.Header, []byte) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.m.ServeFile(rec, httptest.NewRequest(http.MethodGet, in.FilePath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("file %q: %d %s", in.FilePath, rec.Code, rec.Body)
	}
	return rec.Header(), rec.Body.Bytes()
}

func checkSong(t *testing.T, e *env, in *Info, want []byte) {
	t.Helper()
	done := e.waitStatus(t, "p", in.ID, StatusCompleted)
	if _, got := e.content(t, done); !bytes.Equal(got, want) {
		t.Fatalf("file differs from the source: %d bytes, want %d", len(got), len(want))
	}
	it, _ := loadItem("", in.ID)
	if fileExists(e.m.workDir(it.BlobID)) {
		t.Error("work dir left behind")
	}
}

// ─── tests ───────────────────────────────────────────────────────────────────

func TestRaw_ContainersEndToEnd(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	files := map[string][]byte{"webm": webmFile(150000), "m4a": m4aFile("dash", "soun", 150000), "mp3": mp3File(400),
		"ogg": oggFile(), "flac": flacFile(), "wav": wavFile(), "aac": aacFile()}
	for _, noRange := range []bool{false, true} {
		s := &audioSource{files: files, noRange: noRange}
		e := newAudioEnv(t, s)
		for kind, data := range files {
			o, err := e.m.Options(context.Background(), "music", kind, "p")
			if err != nil || !o.Available || len(o.Variants) != 1 || o.Variants[0].Label == "" || len(o.Audio) != 0 {
				t.Fatalf("%s options %+v %v", kind, o, err)
			}
			if o.Variants[0].EstimatedBytes != int64(len(data)) {
				t.Errorf("%s estimate %d, want %d", kind, o.Variants[0].EstimatedBytes, len(data))
			}
			in := e.song(t, kind)
			if in.Status != StatusQueued || in.Container != "" {
				t.Fatalf("%s created %+v", kind, in)
			}
			checkSong(t, e, in, data)
			done, _ := e.m.Get("p", in.ID)
			if done.Container != kind || done.FileBytes != int64(len(data)) || !strings.HasPrefix(done.FilePath, "/downloads/file."+kind+"?") {
				t.Errorf("%s completed %+v", kind, done)
			}
			h, _ := e.content(t, done)
			if h.Get("Content-Type") != containerTypes[kind] || !strings.HasSuffix(h.Get("Content-Disposition"), "Brano."+kind) {
				t.Errorf("%s headers %v", kind, h)
			}
		}
		e.waitIdle(t)
	}
}

func TestRaw_CutConnectionResumes(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := webmFile(300000)
	s := &audioSource{files: map[string][]byte{"a": data}}
	e := newAudioEnv(t, s)
	rawChunk = 1 << 20
	in := e.song(t, "a")
	s.mu.Lock()
	s.cutAfter, s.cuts, s.hits = 100000, 3, nil
	s.mu.Unlock()
	checkSong(t, e, in, data)
	hits, _ := s.log()
	if len(hits) < 4 || !strings.Contains(hits[1], "bytes=95904-") { // 100000 minus the overlap
		t.Errorf("not resumed where it was cut: %v", hits)
	}
}

func TestRaw_CutWithoutRangesStartsOver(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := mp3File(700)
	s := &audioSource{files: map[string][]byte{"a": data}, noRange: true}
	e := newAudioEnv(t, s)
	in := e.song(t, "a")
	s.mu.Lock()
	s.cutAfter, s.cuts = 100000, 2
	s.mu.Unlock()
	checkSong(t, e, in, data)
}

// A source that never gives the whole file must never end up completed.
func TestRaw_AlwaysCutNeverCompletes(t *testing.T) {
	s := &audioSource{files: map[string][]byte{"a": mp3File(700)}, noRange: true}
	e := newAudioEnv(t, s)
	in := e.song(t, "a")
	s.mu.Lock()
	s.cutAfter, s.cuts = 100000, 1<<30
	s.mu.Unlock()
	got := e.waitStatus(t, "p", in.ID, StatusScheduled) // waiting to retry
	if got.Error == "" || got.FilePath != "" {
		t.Fatalf("%+v", got)
	}
}

// The declared length matches, but the file itself is cut.
func TestRaw_TruncatedAtTheSource(t *testing.T) {
	data := m4aFile("dash", "soun", 200000)
	s := &audioSource{files: map[string][]byte{"a": data[:150000]}}
	e := newAudioEnv(t, s)
	if got := e.waitStatus(t, "p", e.song(t, "a").ID, StatusScheduled); !strings.Contains(got.Error, "incompleto") {
		t.Fatalf("%+v", got)
	}
}

// Without a declared length only a file that proves to be whole is kept.
func TestRaw_UnknownLength(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	webm, mp3 := webmFile(100000), mp3File(300)
	s := &audioSource{files: map[string][]byte{"webm": webm, "mp3": mp3}, noRange: true, noLength: true}
	e := newAudioEnv(t, s)
	checkSong(t, e, e.song(t, "webm"), webm)
	checkSong(t, e, e.song(t, "mp3"), mp3) // chunked: a cut would be an error

	// Through /proxy nobody can tell a cut from the end.
	direct := e.m.resolve
	e.m.resolve = func(ctx context.Context, p, id, o string) (Source, error) {
		src, err := direct(ctx, p, id, o)
		src.Direct = false
		return src, err
	}
	s.mu.Lock()
	s.files["mp3b"], s.files["webmb"] = mp3, webm
	s.mu.Unlock()
	checkSong(t, e, e.song(t, "webmb"), webm)
	e.waitStatus(t, "p", e.song(t, "mp3b").ID, StatusFailed)
}

func TestRaw_ExpiredLinkIsResolvedAgain(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := webmFile(200000)
	s := &audioSource{files: map[string][]byte{"a": data}, deadAt: map[string]int64{}}
	e := newAudioEnv(t, s)
	in := e.song(t, "a")
	s.mu.Lock()
	s.resolves, s.hits = nil, nil
	s.deadAt["a/1"] = 100000
	s.mu.Unlock()
	checkSong(t, e, in, data)
	hits, resolves := s.log()
	if len(resolves) != 2 {
		t.Errorf("resolved %d times, want 2", len(resolves))
	}
	for i, h := range hits {
		if i > 0 && strings.Contains(h, "bytes=0-") {
			t.Errorf("started over after the new link: %v", hits)
		}
	}
}

// /proxy turns any refusal into a 502 naming the source's status.
func TestAnswerError_ProxyNamesTheSourceStatus(t *testing.T) {
	resp := func(body string) *http.Response {
		return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader(body))}
	}
	var se statusError
	if err := answerError(resp("upstream 403\n"), true); !errors.As(err, &se) || se != 403 || !se.expired() {
		t.Errorf("proxied: %v", err)
	}
	if err := answerError(resp("upstream 403\n"), false); !errors.As(err, &se) || se != 502 {
		t.Errorf("direct: %v", err)
	}
}

// Another file behind the same link (ads stitched into a podcast): never a
// mix of the two.
func TestRaw_ChangedFileStartsOver(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	for name, grow := range map[string]int{"same size": 0, "another size": 5000} {
		t.Run(name, func(t *testing.T) {
			s := &audioSource{files: map[string][]byte{"a": webmFile(200000)}}
			e := newAudioEnv(t, s)
			in := e.song(t, "a")
			it, _ := loadItem("", in.ID)
			b, _ := loadBlob(it.BlobID)
			_ = os.MkdirAll(e.m.workDir(b.ID), 0o755)
			old := cat(webmFile(200000)[:200], noise(7, 60000))
			_ = os.WriteFile(filepath.Join(e.m.workDir(b.ID), "audio.part"), old, 0o644)
			_ = os.WriteFile(filepath.Join(e.m.workDir(b.ID), "audio.json"),
				fmt.Appendf(nil, `{"size":%d}`, len(webmFile(200000))-grow), 0o644)
			checkSong(t, e, in, webmFile(200000))
		})
	}
}

func TestRaw_RedirectFollowedOnce(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := mp3File(700)
	s := &audioSource{files: map[string][]byte{"a": data}, redirect: true}
	e := newAudioEnv(t, s)
	in := e.song(t, "a")
	s.mu.Lock()
	s.hits = nil
	s.mu.Unlock()
	checkSong(t, e, in, data)
	hits, _ := s.log()
	tracked := 0
	for _, h := range hits {
		if strings.HasPrefix(h, "/a/") {
			tracked++
		}
	}
	if tracked != 1 || len(hits) < 5 {
		t.Errorf("tracking link asked %d times over %d requests", tracked, len(hits))
	}
}

func TestRaw_PageInsteadOfAudio(t *testing.T) {
	s := &audioSource{files: map[string][]byte{"a": []byte("<!doctype html><title>Too many requests</title>")}}
	e := newAudioEnv(t, s)
	if _, err := e.m.Options(context.Background(), "music", "a", "p"); !errors.Is(err, errRawText) {
		t.Fatalf("options: %v", err)
	}
	s.mu.Lock()
	s.files["b"] = append([]byte{0}, noise(9, 4000)...)
	s.mu.Unlock()
	if o, err := e.m.Options(context.Background(), "music", "b", "p"); err != nil || o.Available || o.Reason == "" {
		t.Fatalf("unknown format: %+v %v", o, err)
	}
}

func TestRaw_ResumesAfterRestart(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := webmFile(300000)
	s := &audioSource{files: map[string][]byte{"a": data}}
	e := newAudioEnv(t, s)
	in := e.song(t, "a")
	it, _ := loadItem("", in.ID)
	b, _ := loadBlob(it.BlobID)
	_ = os.MkdirAll(e.m.workDir(b.ID), 0o755)
	_ = os.WriteFile(filepath.Join(e.m.workDir(b.ID), "audio.part"), data[:150000], 0o644)
	setBlob(b.ID, `status='running'`)
	s.mu.Lock()
	s.hits = nil
	s.mu.Unlock()
	e.m.recoverAfterRestart()
	checkSong(t, e, in, data)
	if hits, _ := s.log(); !strings.Contains(hits[0], "bytes=145904-") {
		t.Errorf("first request after the restart: %s", hits[0])
	}
}

func TestRaw_CancelMidway(t *testing.T) {
	s := &audioSource{files: map[string][]byte{"a": webmFile(300000)}}
	e := newAudioEnv(t, s)
	in := e.song(t, "a")
	it, _ := loadItem("", in.ID)
	var once sync.Once
	videoStreamingActive = func() bool { // called before each range
		if fileExists(e.m.workDir(it.BlobID)) {
			once.Do(func() { _ = e.m.Cancel("p", in.ID) })
		}
		return false
	}
	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if got, _ := e.m.Get("p", in.ID); got.Status != StatusCanceled {
		t.Fatalf("%+v", got)
	}
	if left, _ := os.ReadDir(e.m.dir); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

func TestRaw_SpaceAckAndShared(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := webmFile(200000)
	s := &audioSource{files: map[string][]byte{"a": data}}
	e := newAudioEnv(t, s)
	e.set("download_quota_gb", "0.0001")
	var ua ErrUnavailable
	if _, err := e.m.Create(context.Background(), CreateRequest{Owner: "p", PluginID: "music", ItemMeta: ItemMeta{StreamID: "a"}}); !errors.As(err, &ua) {
		t.Fatalf("over quota: %v", err)
	}
	e.set("download_quota_gb", "1")
	in := e.song(t, "a")
	checkSong(t, e, in, data)
	other := e.create(t, "q", func(r *CreateRequest) { r.PluginID, r.StreamID = "music", "a" })
	if other.Status != StatusCompleted || !other.Shared {
		t.Fatalf("not shared: %+v", other)
	}
	e.set("download_delete_after_fetch", "1")
	if err := e.m.Ack("p", in.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.m.Get("q", other.ID); got == nil || got.FilePath == "" {
		t.Fatal("the other profile lost the file")
	}
	if err := e.m.Ack("q", other.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(e.m.dir); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

// An album resolves one song at a time, only when its turn comes; a missing
// first song doesn't refuse the rest.
func TestRaw_BatchOneAtATime(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	s := &audioSource{files: map[string][]byte{}}
	var items []ItemMeta
	for i := range 120 {
		id := fmt.Sprintf("s%03d", i)
		if i > 0 {
			s.files[id] = webmFile(2000)
		}
		items = append(items, ItemMeta{StreamID: id, MediaID: id, Title: id})
	}
	e := newAudioEnv(t, s)
	infos, _, err := e.m.CreateBatch(context.Background(), BatchRequest{Owner: "p", PluginID: "music", Items: items})
	if err != nil || len(infos) != 120 {
		t.Fatalf("batch: %d %v", len(infos), err)
	}
	if _, resolves := s.log(); len(resolves) != 2 {
		t.Fatalf("%d resolves to queue the album", len(resolves))
	}
	e.m.dispatch(context.Background())
	e.m.mu.Lock()
	n := len(e.m.live)
	e.m.mu.Unlock()
	if n > 1 {
		t.Fatalf("%d songs at once", n)
	}
	e.waitStatus(t, "p", infos[119].ID, StatusCompleted)
	_, resolves := s.log()
	for i, id := range resolves[2:] {
		if id != items[i].StreamID {
			t.Fatalf("resolve %d is %s, not in album order", i, id)
		}
	}
}

func TestRaw_GapAndHold(t *testing.T) {
	s := &audioSource{files: map[string][]byte{}}
	for i := range 5 {
		s.files[fmt.Sprint(i)] = webmFile(2000)
	}
	e := newAudioEnv(t, s)
	for i := range 5 {
		e.song(t, fmt.Sprint(i))
	}
	s.mu.Lock()
	s.files, s.resolves = map[string][]byte{}, nil
	s.mu.Unlock()
	run := func() int {
		e.m.dispatch(context.Background())
		e.waitIdle(t)
		_, r := s.log()
		return len(r)
	}
	for range 10 {
		run()
	}
	if n := run(); n != rawFailStreak {
		t.Fatalf("%d songs tried on a source that refuses, want %d", n, rawFailStreak)
	}
	now := time.Now().Add(rawHold + time.Second)
	e.m.now = func() time.Time { return now }
	rawGap = time.Hour
	if n := run(); n != rawFailStreak+1 {
		t.Fatalf("queue still on hold (%d)", n)
	}
	if n := run(); n != rawFailStreak+1 {
		t.Fatal("no pause between two songs")
	}
}

// Someone listening doesn't stop the songs; someone watching does. A video
// job on hold doesn't take the songs' place.
func TestRaw_LaneAndPause(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	data := webmFile(2000)
	s := &audioSource{files: map[string][]byte{"a": data, "b": data}}
	e := newAudioEnv(t, s)
	e.streaming.Store(true) // any session, music included
	e.m.mu.Lock()
	e.m.live["film"] = &liveJob{cancel: func() {}} // a film, running but on hold
	e.m.mu.Unlock()
	in := e.song(t, "a")
	deadline := time.Now().Add(5 * time.Second)
	for got := in; got.Status != StatusCompleted; got, _ = e.m.Get("p", in.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("held by a video job: %+v", got)
		}
		e.m.dispatch(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
	e.m.mu.Lock()
	delete(e.m.live, "film")
	e.m.mu.Unlock()
	videoStreamingActive = func() bool { return true }
	in = e.song(t, "b")
	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if got, _ := e.m.Get("p", in.ID); got.Status != StatusQueued {
		t.Fatalf("started while someone watches: %+v", got)
	}
}

func TestVideoStreamingActive_IgnoresAudioSessions(t *testing.T) {
	prev := isAudioPlugin
	isAudioPlugin = func(id string) bool { return id == "music" }
	defer func() { isAudioPlugin = prev }()
	managers.Sessions.Register("raw-test-music", &managers.StreamSession{PluginID: "music", DeviceID: "raw-test"})
	defer managers.Sessions.RevokeDevice("raw-test")
	if !streamingActive() || videoStreamingActive() {
		t.Fatal("music counted as watching")
	}
	managers.Sessions.Register("raw-test-film", &managers.StreamSession{PluginID: "film", DeviceID: "raw-test"})
	if !videoStreamingActive() {
		t.Fatal("a film doesn't count as watching")
	}
}

// Files and links made before audio downloads existed keep working.
func TestRaw_MKVUnchanged(t *testing.T) {
	SetSignKey([]byte("k"))
	defer SetSignKey(nil)
	e := newEnv(t)
	in := e.create(t, "p")
	if in.Container != "mkv" {
		t.Fatalf("queued container %q", in.Container)
	}
	done := e.waitStatus(t, "p", in.ID, StatusCompleted)
	if done.Container != "mkv" || !strings.HasPrefix(done.FilePath, "/downloads/file.mkv?") {
		t.Fatalf("%+v", done)
	}
	h, _ := e.content(t, done)
	if h.Get("Content-Type") != "video/x-matroska" || !strings.HasSuffix(h.Get("Content-Disposition"), ".mkv") {
		t.Fatalf("headers %v", h)
	}
	old := *done
	old.FilePath = strings.Replace(done.FilePath, "file.mkv", "file", 1)
	e.content(t, &old)
	if k := dedupeKey("p", "s", Selection{Height: 720, Bandwidth: 1}); k != "p\x00s\x00{\"height\":720,\"bandwidth\":1}" {
		t.Fatalf("the keys of existing files changed: %q", k)
	}
}
