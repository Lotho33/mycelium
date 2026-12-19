package api

// Tests for admin_log.go: the LogBuffer ring buffer (Write/Append/snapshot,
// file sink, empty-line dropping, timestamp prefixing) and the admin SSE log
// handlers (getLogsSSE / streamLogSSE): snapshot delivery, live line
// delivery on ticks, CR/LF sanitization, buffer-wrap clamping, and the
// error paths (no http.Flusher, empty buffer, session gate on the route).
//
// Determinism rules honoured here: httptest only, no network/Redis/DB, no
// fixed sleeps for the SSE ticks (poll with deadlines instead), no
// t.Parallel, and every touched global (UILogs, os.Stdout, adminSessionKey)
// is restored via t.Cleanup. The tick-20 session re-check inside
// streamLogSSE is deliberately left untested: it needs 20 real seconds.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// streamTickTimeout bounds waits for content that only appears on a
	// stream tick (the ticker fires once per second). Generous for slow CI.
	streamTickTimeout = 10 * time.Second
	// streamExitTimeout bounds how long a cancelled stream may take to exit.
	streamExitTimeout = 5 * time.Second
)

// logTimestampRe matches the prefix LogBuffer.Write prepends to lines that
// don't already start with a digit. Note the production layout uses a
// slash-separated date: "2006/01/02 15:04:05".
var logTimestampRe = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// redirectStdout silences os.Stdout for the duration of a test:
// LogBuffer.Write mirrors every line there (production wires it up via
// log.SetOutput(api.UILogs) in cmd/server).
func redirectStdout(t *testing.T) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "uilogs-stdout")
	if err != nil {
		t.Fatalf("temp stdout: %v", err)
	}
	prev := os.Stdout
	os.Stdout = f
	t.Cleanup(func() {
		os.Stdout = prev
		f.Close()
	})
}

// swapUILogs replaces the global UILogs buffer for the duration of a test
// (getLogsSSE reads it live) and restores the original pointer on cleanup.
func swapUILogs(t *testing.T) *LogBuffer {
	t.Helper()
	prev := UILogs
	fresh := &LogBuffer{max: 300}
	UILogs = fresh
	t.Cleanup(func() { UILogs = prev })
	return fresh
}

// syncBodyWriter is a thread-safe http.ResponseWriter + http.Flusher for
// capturing streamLogSSE output while the handler still runs in a goroutine.
type syncBodyWriter struct {
	mu   sync.Mutex
	hdr  http.Header
	body bytes.Buffer
	code int
}

func (w *syncBodyWriter) Header() http.Header         { return w.hdr }
func (w *syncBodyWriter) Write(p []byte) (int, error) { return w.writeLocked(p) }
func (w *syncBodyWriter) WriteHeader(code int)        { w.code = code }
func (w *syncBodyWriter) Flush()                      {}

func (w *syncBodyWriter) writeLocked(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

// String / snapshotHeaders lock, so the test can read while the handler
// writes. Call snapshotHeaders after the stream exits for a stable view.
func (w *syncBodyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

func (w *syncBodyWriter) snapshotHeaders() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hdr.Clone()
}

// startStream runs streamLogSSE against snap in a goroutine with a
// cancelable request context; cancel always runs on cleanup so a failed
// assertion never leaves the stream ticking.
func startStream(t *testing.T, snap func() ([]string, int64)) (*syncBodyWriter, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &syncBodyWriter{hdr: make(http.Header)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil).WithContext(ctx)
		streamLogSSE(w, req, snap)
	}()
	t.Cleanup(cancel)
	return w, cancel, done
}

// waitForBody polls w for want with short sleeps and a hard deadline, so
// tick-dependent content is waited for without any fixed long sleep.
func waitForBody(t *testing.T, w *syncBodyWriter, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(w.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q; body so far: %q", want, w.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitStreamExit(t *testing.T, done <-chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("stream did not exit after context cancellation")
	}
}

// --- LogBuffer ---

func TestLogBuffer_Write(t *testing.T) {
	redirectStdout(t)
	buf := &LogBuffer{max: 10}

	// Already timestamped (starts with a digit): stored as-is, minus the
	// surrounding whitespace.
	stamped := "  2026-01-02 10:00:00 already stamped  "
	n, err := buf.Write([]byte(stamped))
	if n != len(stamped) || err != nil {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(stamped))
	}
	lines, total := buf.snapshot()
	if len(lines) != 1 || lines[0] != "2026-01-02 10:00:00 already stamped" {
		t.Fatalf("lines = %q, want the trimmed original", lines)
	}
	if total != 1 {
		t.Fatalf("total = %d, want 1", total)
	}

	// Bare message: prefixed with a server-clock timestamp.
	buf.Write([]byte("plain message"))
	lines, total = buf.snapshot()
	if len(lines) != 2 || !logTimestampRe.MatchString(lines[1]) ||
		!strings.HasSuffix(lines[1], "plain message") {
		t.Fatalf("lines = %q, want a timestamp-prefixed 'plain message'", lines)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2", total)
	}

	// Empty and whitespace-only writes are dropped without changing state,
	// but still report the full length with no error.
	for _, p := range []string{"", "   ", "\t\n"} {
		n, err := buf.Write([]byte(p))
		if n != len(p) || err != nil {
			t.Errorf("Write(%q) = (%d, %v), want (%d, nil)", p, n, err, len(p))
		}
	}
	if _, total := buf.snapshot(); total != 2 {
		t.Fatalf("total = %d after empty writes, want 2", total)
	}
	if lines, _ := buf.snapshot(); len(lines) != 2 {
		t.Fatalf("lines = %q after empty writes, want 2 entries", lines)
	}
}

func TestLogBuffer_RingTrimAndTotal(t *testing.T) {
	redirectStdout(t)
	buf := &LogBuffer{max: 3}
	for i := 1; i <= 5; i++ {
		buf.Append(fmt.Sprintf("line %d", i))
	}
	lines, total := buf.snapshot()
	if len(lines) != 3 || lines[0] != "line 3" || lines[2] != "line 5" {
		t.Fatalf("lines = %q, want the last 3 of 5 appends", lines)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5 (monotonic, not capped at max)", total)
	}
	// total keeps counting past the point where the ring drops lines.
	buf.Append("line 6")
	if _, total := buf.snapshot(); total != 6 {
		t.Fatalf("total = %d after 6 appends, want 6", total)
	}
	if lines, _ := buf.snapshot(); strings.Join(lines, ",") != "line 4,line 5,line 6" {
		t.Fatalf("lines = %q, want line 4..6", lines)
	}
}

func TestLogBuffer_SetFileOutput_Sink(t *testing.T) {
	redirectStdout(t)
	var sink bytes.Buffer
	buf := &LogBuffer{max: 5}
	buf.SetFileOutput(&sink)
	buf.Write([]byte("2026-01-02 10:00:00 to sink"))
	buf.SetFileOutput(nil)
	buf.Write([]byte("2026-01-02 10:00:01 after detach"))
	if got := sink.String(); got != "2026-01-02 10:00:00 to sink\n" {
		t.Fatalf("sink = %q, want only the line written while attached", got)
	}
}

func TestLogBuffer_Append(t *testing.T) {
	buf := &LogBuffer{max: 3}
	buf.Append("") // dropped, not stored
	if lines, total := buf.snapshot(); len(lines) != 0 || total != 0 {
		t.Fatalf("empty Append stored: lines=%q total=%d", lines, total)
	}
	for _, line := range []string{"one", "two", "three", "four"} {
		buf.Append(line)
	}
	lines, total := buf.snapshot()
	if strings.Join(lines, ",") != "two,three,four" {
		t.Fatalf("lines = %q, want two,three,four (ring dropped 'one')", lines)
	}
	if total != 4 {
		t.Fatalf("total = %d, want 4", total)
	}
}

func TestLogBuffer_SnapshotReturnsCopy(t *testing.T) {
	buf := &LogBuffer{max: 5}
	buf.Append("first")
	buf.Append("second")
	lines, total := buf.snapshot()
	lines[0] = "mutated"
	again, total2 := buf.snapshot()
	if again[0] != "first" || len(again) != 2 {
		t.Fatalf("buffer mutated through snapshot: %q", again)
	}
	if total != 2 || total2 != 2 {
		t.Fatalf("total = %d/%d, want 2/2", total, total2)
	}
}

// --- SSE line sanitization ---

func TestSseLine_NeutralizesLineBreaks(t *testing.T) {
	// A CR or LF inside a data field would end it and let plugin-controlled
	// text inject SSE fields of its own; both must become spaces.
	cases := []struct{ in, want string }{
		{"", ""},
		{"plain", "plain"},
		{"a\rb", "a b"},
		{"a\nb", "a b"},
		{"a\r\nb", "a  b"}, // CR and LF each become their own space
		{"2026-01-02 10:00:00 ok", "2026-01-02 10:00:00 ok"},
	}
	for _, c := range cases {
		got := sseLine.Replace(c.in)
		if got != c.want || strings.ContainsAny(got, "\r\n") {
			t.Errorf("sseLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// --- streamLogSSE / getLogsSSE handlers ---

// The snapshot is flushed immediately; lines appended afterwards arrive on
// the next tick (≤1s), followed by a heartbeat comment.
func TestStreamLogSSE_StreamsSnapshotThenLiveLines(t *testing.T) {
	buf := &LogBuffer{max: 10}
	buf.Append("early line")
	w, cancel, done := startStream(t, buf.snapshot)

	waitForBody(t, w, "data: early line\n\n", streamExitTimeout)

	buf.Append("late line")
	waitForBody(t, w, "data: late line\n\n", streamTickTimeout)
	waitForBody(t, w, ": heartbeat\n\n", streamTickTimeout)

	cancel()
	waitStreamExit(t, done, streamExitTimeout)

	hdr := w.snapshotHeaders()
	for name, want := range map[string]string{
		"Content-Type":      "text/event-stream",
		"Cache-Control":     "no-cache",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	} {
		if got := hdr.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// If the ring wrapped between two snapshots, the stream may only send the
// lines that survived; the start index must clamp to 0, never go negative.
func TestStreamLogSSE_WrappedBufferSendsSurvivorsOnly(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	snap := func() ([]string, int64) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return []string{"old-1", "old-2"}, 10
		}
		return []string{"new-1"}, 15 // 5 lines "new", only 1 survived the wrap
	}
	w, cancel, done := startStream(t, snap)
	waitForBody(t, w, "data: new-1\n\n", streamTickTimeout)
	cancel()
	waitStreamExit(t, done, streamExitTimeout)

	body := w.String()
	if n := strings.Count(body, "data: old-1\n\n"); n != 1 {
		t.Errorf("initial line sent %d times, want exactly 1: %q", n, body)
	}
	if n := strings.Count(body, "data: old-2\n\n"); n != 1 {
		t.Errorf("initial line sent %d times, want exactly 1: %q", n, body)
	}
	if n := strings.Count(body, "data: new-1\n\n"); n != 1 {
		t.Errorf("surviving line sent %d times, want exactly 1: %q", n, body)
	}
}

// total advanced by 2 while 6 lines are present: only the last 2 are new and
// must be sent; the 4 older ones must not be re-broadcast.
func TestStreamLogSSE_SendsOnlyLastNewCountLines(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	snap := func() ([]string, int64) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return []string{"a", "b", "c", "d"}, 4
		}
		return []string{"a", "b", "c", "d", "e", "f"}, 6
	}
	w, cancel, done := startStream(t, snap)
	waitForBody(t, w, "data: e\n\n", streamTickTimeout)
	cancel()
	waitStreamExit(t, done, streamExitTimeout)

	body := w.String()
	for _, line := range []string{"a", "b", "c", "d", "e", "f"} {
		if n := strings.Count(body, "data: "+line+"\n\n"); n != 1 {
			t.Errorf("line %q sent %d times, want exactly 1: %q", line, n, body)
		}
	}
}

// plainWriter implements http.ResponseWriter but deliberately NOT
// http.Flusher, to drive the "streaming not supported" error path.
type plainWriter struct {
	hdr  http.Header
	body bytes.Buffer
	code int
}

func (w *plainWriter) Header() http.Header         { return w.hdr }
func (w *plainWriter) Write(p []byte) (int, error) { return w.body.Write(p) }
func (w *plainWriter) WriteHeader(code int)        { w.code = code }

func TestStreamLogSSE_WithoutFlusherIsRejected(t *testing.T) {
	snapshotCalled := false
	snap := func() ([]string, int64) {
		snapshotCalled = true
		return nil, 0
	}
	w := &plainWriter{hdr: make(http.Header)}
	streamLogSSE(w, httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil), snap)
	if w.code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.code)
	}
	if !strings.Contains(w.body.String(), "streaming not supported") {
		t.Errorf("body = %q, want 'streaming not supported'", w.body.String())
	}
	if snapshotCalled {
		t.Error("buffer read before the flusher check")
	}
}

// The real handler against the UILogs global: reads the buffer, sanitizes
// CR/LF, and sets the SSE headers. The request context is cancelled up
// front, so the stream ends right after the initial snapshot flush.
func TestGetLogsSSE_StreamsBufferLinesSanitized(t *testing.T) {
	buf := swapUILogs(t)
	buf.Append("2026-01-02 10:00:00 plain line")
	buf.Append("plugin\r\ninjection: event")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	getLogsSSE(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	for name, want := range map[string]string{
		"Content-Type":      "text/event-stream",
		"Cache-Control":     "no-cache",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	body := rec.Body.String()
	if !strings.Contains(body, "data: 2026-01-02 10:00:00 plain line\n\n") {
		t.Errorf("plain line missing from stream: %q", body)
	}
	// CR and LF each became a space, so no raw CR may reach the wire.
	if !strings.Contains(body, "data: plugin  injection: event\n\n") || strings.Contains(body, "\r") {
		t.Errorf("CR/LF not neutralized in stream: %q", body)
	}
}

func TestGetLogsSSE_EmptyBufferStreamsNothing(t *testing.T) {
	swapUILogs(t) // fresh, empty buffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	getLogsSSE(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("empty buffer produced body %q", rec.Body.String())
	}
}

// --- route wiring and session gate ---

func TestAdminLogsRoute_SessionGate(t *testing.T) {
	prevKey := adminSessionKey
	t.Cleanup(func() { SetAdminSessionKey(prevKey) })

	mux := http.NewServeMux()
	AdminRoutes(mux)

	// SSE clients (Accept: text/event-stream) get a JSON 401, not a redirect.
	t.Run("sse client without session gets 401", func(t *testing.T) {
		SetAdminSessionKey(nil) // fail closed: no cookie can be valid without a key
		req := httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil)
		req.Header.Set("Accept", "text/event-stream")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "non autorizzato") {
			t.Errorf("body = %q, want the 401 JSON detail", rec.Body.String())
		}
	})

	t.Run("browser client without session is redirected to login", func(t *testing.T) {
		SetAdminSessionKey(nil)
		req := httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
			t.Fatalf("got %d Location %q, want 303 to /admin/login",
				rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("valid session reaches the handler", func(t *testing.T) {
		SetAdminSessionKey([]byte("admin-log-route-test"))
		swapUILogs(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "/admin/logs/stream", nil).WithContext(ctx)
		req.Header.Set("Accept", "text/event-stream")
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", ct)
		}
	})
}
