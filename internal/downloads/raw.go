package downloads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// Direct audio files: songs and podcast episodes, which music/podcast plugins
// resolve to one plain file instead of an HLS playlist. The file is kept as
// the source serves it (no ffmpeg), fetched in byte ranges so a job resumes
// where it stopped, and named after what its bytes say it is (audiofile.go).
//
// These jobs run in a lane of their own, one at a time with a breath between
// two: next to the video jobs, so a film (or a film on hold) never blocks an
// album, and paced so an album never hits the source in a burst.

const (
	rawVariantID = "audio" // the only variant offered
	rawHeadLen   = 64 << 10
	// rawOverlap is how many bytes already on disk each continuation asks for
	// again: if they differ, the file behind the link is another one.
	rawOverlap      = 4 << 10
	rawMaxFails     = 5 // consecutive, without real progress
	rawMaxRefreshes = 3
	rawMaxRestarts  = 2
	// rawFailStreak failed jobs in a row put a plugin on hold for rawHold: a
	// source that refuses one song would refuse the other ninety too.
	rawFailStreak = 3
	rawHold       = 15 * time.Minute
)

// Vars so tests can shrink them.
var (
	rawChunk   int64 = 8 << 20
	rawGap           = 4 * time.Second // between two jobs, plus up to as much again
	rawBackoff       = 2 * time.Second // times the consecutive failures
)

// isAudioPlugin reports whether pluginID serves music or podcasts.
var isAudioPlugin = func(pluginID string) bool { return engine.LuaPlugins.IsAudio(pluginID) }

// videoStreamingActive is streamingActive without the audio plugins'
// sessions: someone is watching, not listening.
var videoStreamingActive = func() bool {
	return managers.Sessions.ActiveWithinFunc(streamingIdle, func(s *managers.StreamSession) bool {
		return !isAudioPlugin(s.PluginID)
	})
}

var (
	errRawChanged = errors.New("il file della sorgente è cambiato durante il download")
	errRawText    = errors.New("la sorgente ha risposto con una pagina invece che con un file audio")
	errRawDisk    = errors.New("scrittura su disco")
)

// statusError is an HTTP answer that isn't the file.
type statusError int

func (e statusError) Error() string { return "HTTP " + strconv.Itoa(int(e)) }

// expired: the link is dead, only a new resolve gives a working one.
func (e statusError) expired() bool {
	switch int(e) {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	}
	return false
}

// answerError is the statusError of resp. /proxy answers 502 whatever the
// source said, and names the source's status in the body.
func answerError(resp *http.Response, proxied bool) error {
	if proxied && resp.StatusCode == http.StatusBadGateway {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		if s, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "upstream "); ok {
			if n, err := strconv.Atoi(s); err == nil {
				return statusError(n)
			}
		}
	}
	return statusError(resp.StatusCode)
}

// getRange asks u for bytes from..to (inclusive). Always a closed range:
// /proxy relays those untouched, while it handles a whole body as a video
// segment to clean up.
func (m *Manager) getRange(ctx context.Context, u string, a *sourceAccess, from, to int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	req.Header.Set("Accept-Encoding", "identity")
	if a != nil {
		// Several podcast hosts refuse Go's default; the plugin's own wins (do).
		req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Mycelium)")
	}
	resp, err := m.do(req, a)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength < 0 && resp.StatusCode == http.StatusOK && (resp.Header.Get("Icy-Name") != "" || resp.Header.Get("Icy-Br") != "") {
		resp.Body.Close()
		return nil, ErrUnavailable{"Le dirette non si possono scaricare"}
	}
	return resp, nil
}

// contentRange parses "bytes a-b/total" (total -1 for "*").
func contentRange(h string) (a, b, total int64, ok bool) {
	h, ok = strings.CutPrefix(strings.TrimSpace(h), "bytes ")
	span, tot, ok2 := strings.Cut(h, "/")
	from, to, ok3 := strings.Cut(span, "-")
	if !ok || !ok2 || !ok3 {
		return 0, 0, 0, false
	}
	a, err1 := strconv.ParseInt(from, 10, 64)
	b, err2 := strconv.ParseInt(to, 10, 64)
	total = -1
	var err3 error
	if tot != "*" {
		total, err3 = strconv.ParseInt(tot, 10, 64)
	}
	return a, b, total, err1 == nil && err2 == nil && err3 == nil && a >= 0 && b >= a && (total < 0 || b < total)
}

// ─── options ─────────────────────────────────────────────────────────────────

// peekRaw reads the head of src's file: what it is and how long (-1 =
// unknown).
func (m *Manager) peekRaw(ctx context.Context, src Source) (audioInfo, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := m.getRange(ctx, src.URL, accessFor(src), 0, rawHeadLen-1)
	if err != nil {
		return audioInfo{}, -1, err
	}
	defer resp.Body.Close()
	size := int64(-1)
	switch resp.StatusCode {
	case http.StatusOK:
		size = resp.ContentLength
	case http.StatusPartialContent:
		_, _, total, ok := contentRange(resp.Header.Get("Content-Range"))
		if ok {
			size = total
		}
	default:
		return audioInfo{}, -1, answerError(resp, !src.Direct)
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, rawHeadLen))
	if err != nil && len(head) == 0 {
		return audioInfo{}, size, err
	}
	if looksLikeText(head) {
		return audioInfo{}, size, errRawText
	}
	// have < size, so a head is never judged as a whole file.
	a := inspectAudio(bytes.NewReader(head), int64(len(head)), size)
	if a.Container == "" {
		return a, size, ErrUnavailable{"Formato audio non riconosciuto"}
	}
	if a.Duration == 0 {
		a.Duration = extraDuration(src)
	}
	return a, size, nil
}

func extraDuration(src Source) float64 {
	d, _ := strconv.ParseFloat(src.Extra["duration_sec"], 64)
	return saneDuration(d)
}

// rawOptions is Options for a direct audio file: one variant, no tracks.
func (m *Manager) rawOptions(ctx context.Context, src Source) (Options, error) {
	a, size, err := m.peekRaw(ctx, src)
	if err != nil {
		return Options{}, err
	}
	est := max(size, 0)
	return Options{
		raw:         true,
		DurationSec: a.Duration,
		Variants: []OptVariant{{
			ID: rawVariantID, Bandwidth: a.bitrate(size), Label: a.label(size), Codecs: strings.ToLower(a.Codec), EstimatedBytes: est,
		}},
	}, nil
}

// ─── the job ─────────────────────────────────────────────────────────────────

// rawFetch is one file being fetched into its work dir.
type rawFetch struct {
	m   *Manager
	b   *blob
	src Source
	// url is where the next range is asked: the resolved link, or where it
	// redirected to (a podcast's tracking redirects are followed once).
	url    string
	access *sourceAccess

	f    *os.File
	path string
	off  int64 // bytes on disk, all of them good
	size int64 // -1 until the source tells

	ended bool // the source said it's over without having told the size
	// unsure: over, but the connection just closed: that is also what a cut
	// looks like.
	unsure  bool
	single  bool // ask for the whole rest at once (see run)
	persist time.Time
}

type rawState struct {
	Size int64 `json:"size"`
}

func (r *rawFetch) use(src Source) { r.src, r.url, r.access = src, src.URL, accessFor(src) }

func (r *rawFetch) done() bool { return r.ended || (r.size >= 0 && r.off >= r.size) }

func (r *rawFetch) reset() error {
	r.off, r.size, r.ended, r.unsure = 0, -1, false, false
	return r.f.Truncate(0)
}

func (r *rawFetch) statePath() string { return filepath.Join(filepath.Dir(r.path), "audio.json") }

func (r *rawFetch) setSize(n int64) {
	if n < 0 || n == r.size {
		return
	}
	r.size = n
	raw, _ := json.Marshal(rawState{Size: n})
	_ = os.WriteFile(r.statePath(), raw, 0o644)
	setBlob(r.b.ID, `estimated_bytes=?`, n)
}

// runRaw produces a blob's file from a direct audio source. Safe to interrupt
// at any point: what is on disk is checked against the source on resume.
func (m *Manager) runRaw(ctx context.Context, b *blob, src Source) error {
	work := m.workDir(b.ID)
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	r := &rawFetch{m: m, b: b, path: filepath.Join(work, "audio.part"), size: -1}
	r.use(src)
	f, err := os.OpenFile(r.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	r.f = f
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		r.off = fi.Size()
		var st rawState
		if raw, err := os.ReadFile(r.statePath()); err == nil && json.Unmarshal(raw, &st) == nil && st.Size > 0 {
			r.size = st.Size
		}
		if r.size >= 0 && r.off > r.size {
			_ = r.reset()
		}
	}
	if err := r.run(ctx); err != nil {
		return err
	}

	a := inspectAudio(f, r.off, r.off)
	switch {
	case r.off == 0:
		return errors.New("risposta vuota")
	case a.Container == "":
		_ = r.reset()
		return ErrUnavailable{"Formato audio non riconosciuto"}
	case a.Truncated:
		_ = r.reset()
		return errors.New("la sorgente ha dato un file incompleto")
	case r.unsure && !a.Verified:
		return ErrUnavailable{"La sorgente non dice quanto è lungo il file: non si può sapere se è arrivato intero"}
	}
	if a.Duration == 0 {
		a.Duration = extraDuration(r.src)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("%w: %v", errRawDisk, err)
	}
	setBlob(b.ID, `container=?, quality_label=?, duration_sec=?, estimated_bytes=?`, a.Container, a.label(r.off), a.Duration, r.off)
	final := m.rawPath(b.ID, a.Container)
	if err := os.Rename(r.path, final); err != nil {
		return fmt.Errorf("finalizzazione file: %w", err)
	}
	if ctx.Err() != nil { // Cancel/Delete may have looked for files just before the rename
		_ = os.Remove(final)
		return ctx.Err()
	}
	_ = os.RemoveAll(work)
	setBlob(b.ID, `status=?, progress=1, file_bytes=?, completed_at=?, error=''`, StatusCompleted, r.off, m.now().Unix())
	return nil
}

// run fetches until the file is whole, getting over cut connections, links
// that expire half way (a new resolve) and a file that changes under it (from
// zero).
func (r *rawFetch) run(ctx context.Context) error {
	fails, refreshes, restarts := 0, 0, 0
	high := r.off
	for !r.done() {
		if err := r.m.hold(ctx, r.b.ID, videoStreamingActive); err != nil {
			return err
		}
		err := r.step(ctx)
		if err == nil {
			fails, high = 0, max(high, r.off)
			continue
		}
		var ua ErrUnavailable
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &ua), errors.Is(err, errNoSpace), errors.Is(err, errRawDisk):
			return err
		case errors.Is(err, errRawChanged):
			if restarts++; restarts > rawMaxRestarts {
				return err
			}
			log.Printf("[downloads] blob %s: %v, riparto da zero", r.b.ID, err)
			if err := r.reset(); err != nil {
				return fmt.Errorf("%w: %v", errRawDisk, err)
			}
			// Some hosts build the file at every request (ads stitched into
			// podcasts): one request then has to give all of it.
			r.single, high = true, 0
			r.url = r.src.URL
			continue
		}
		if r.off > high+256<<10 { // it does move forward, however often it is cut
			fails = 0
		}
		high = max(high, r.off)
		fails++
		log.Printf("[downloads] blob %s audio a %d byte: tentativo %d/%d fallito: %v", r.b.ID, r.off, fails, rawMaxFails, err)
		if fails >= rawMaxFails {
			return fmt.Errorf("audio: %w", err)
		}
		var se statusError
		dead := errors.As(err, &se) && se.expired()
		if r.url != r.src.URL {
			r.url = r.src.URL // the redirect's target, not the link itself
		} else if dead || fails%2 == 0 {
			if refreshes++; refreshes > rawMaxRefreshes {
				return fmt.Errorf("audio: %w", err)
			}
			src, rerr := r.m.resolveRaw(ctx, r.b)
			if rerr != nil && dead {
				return rerr // nothing to go on with, and no reason to insist
			}
			if rerr == nil {
				r.use(src)
			}
		}
		select {
		case <-time.After(time.Duration(fails) * rawBackoff):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// resolveRaw resolves b again, for a fresh link to the same file.
func (m *Manager) resolveRaw(ctx context.Context, b *blob) (Source, error) {
	src, err := m.resolve(ctx, b.PluginID, b.StreamID, b.Owner)
	if err == nil && (src.IsLive || src.IsHLS) {
		err = ErrUnavailable{"La sorgente non è più un file audio"}
	}
	return src, err
}

// step asks for the next range and appends what comes. What was appended
// before an error stays: it is good.
func (r *rawFetch) step(ctx context.Context) error {
	budget := r.m.AvailableBytes()
	if budget <= 0 {
		return errNoSpace
	}
	from := max(0, r.off-rawOverlap)
	to := from + rawChunk - 1
	if r.size > 0 {
		if r.single {
			to = r.size - 1
		}
		to = min(to, r.size-1)
	} else if r.single {
		to = from + maxResourceBytes
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(downloadIdle, cancel)
	defer idle.Stop()
	resp, err := r.m.getRange(ctx, r.url, r.access, from, to)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body := throttle(ctx, idleReader{resp.Body, idle})

	switch resp.StatusCode {
	case http.StatusPartialContent:
		a, b, total, ok := contentRange(resp.Header.Get("Content-Range"))
		if !ok || a != from {
			return fmt.Errorf("intervallo non valido dalla sorgente (%q)", resp.Header.Get("Content-Range"))
		}
		if r.off > 0 && r.size >= 0 && total >= 0 && total != r.size {
			return errRawChanged
		}
		if err := r.matches(body, from, b); err != nil {
			return err
		}
		r.setSize(total)
		if err := r.fits(budget); err != nil {
			return err
		}
		if total < 0 && b+1 <= r.off {
			r.ended = true // asked for more, only got what was already here
			return nil
		}
		if err := r.append(body, b+1-r.off, budget); err != nil {
			return err
		}
	case http.StatusOK:
		// No ranges here: the whole file, from the start.
		if err := r.reset(); err != nil {
			return fmt.Errorf("%w: %v", errRawDisk, err)
		}
		r.setSize(resp.ContentLength)
		if err := r.fits(budget); err != nil {
			return err
		}
		if err := r.append(body, resp.ContentLength, budget); err != nil {
			return err
		}
		if resp.ContentLength < 0 {
			r.ended = true
			// /proxy hides how the source ended the body.
			r.unsure = !r.src.Direct || (resp.ProtoMajor == 1 && len(resp.TransferEncoding) == 0)
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if r.off > 0 {
			return errRawChanged // shorter than what is already here
		}
		return statusError(resp.StatusCode)
	default:
		return answerError(resp, !r.src.Direct)
	}
	if r.src.Direct && resp.Request != nil {
		r.url = resp.Request.URL.String()
	}
	return nil
}

// fits refuses a file larger than the space left.
func (r *rawFetch) fits(budget int64) error {
	if need := r.size - r.off; r.size >= 0 && need > budget {
		return spaceError(need, budget)
	}
	return nil
}

// matches reads the overlap (from..r.off) and compares it with the disk.
func (r *rawFetch) matches(body io.Reader, from, last int64) error {
	n := r.off - from
	if n == 0 {
		return nil
	}
	if last+1 < r.off {
		return errRawChanged
	}
	got := make([]byte, n)
	if _, err := io.ReadFull(body, got); err != nil {
		return err
	}
	if !bytes.Equal(got, readAt(r.f, from, n)) {
		return errRawChanged
	}
	return nil
}

// append writes want bytes of body (-1 = to its end) after what is there.
func (r *rawFetch) append(body io.Reader, want, budget int64) error {
	buf := make([]byte, 64<<10)
	var n int64
	for want < 0 || n < want {
		p := buf
		if want >= 0 {
			p = buf[:min(int64(len(buf)), want-n)]
		}
		k, err := body.Read(p)
		if k > 0 {
			if r.off == 0 && looksLikeText(p[:k]) {
				return errRawText
			}
			if n+int64(k) > budget {
				return errNoSpace
			}
			if _, werr := r.f.WriteAt(p[:k], r.off); werr != nil {
				return fmt.Errorf("%w: %v", errRawDisk, werr)
			}
			n += int64(k)
			r.off += int64(k)
			r.report()
		}
		if err == io.EOF {
			if want >= 0 && n < want {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *rawFetch) report() {
	frac := 0.0
	if r.size > 0 {
		frac = min(0.999, float64(r.off)/float64(r.size))
	}
	r.m.setProgress(r.b.ID, frac, r.off)
	if time.Since(r.persist) > 10*time.Second {
		r.persist = time.Now()
		setBlob(r.b.ID, `progress=?, file_bytes=?`, frac, r.off)
	}
}

// ─── the lane ────────────────────────────────────────────────────────────────

// audioLane is the scheduling state of the audio jobs.
type audioLane struct {
	next   time.Time            // no job starts before
	streak map[string]int       // plugin → failed jobs in a row
	hold   map[string]time.Time // plugin → on hold until
}

// dispatchAudio starts the next audio job, if none is running. It waits only
// for someone *watching*: listening takes no bandwidth to speak of, and goes
// on for hours.
func (m *Manager) dispatchAudio(ctx context.Context) {
	now := m.now()
	m.mu.Lock()
	busy := now.Before(m.audio.next)
	for _, lj := range m.live {
		busy = busy || lj.raw
	}
	m.mu.Unlock()
	if busy || (pauseWhileStreaming() && videoStreamingActive()) {
		return
	}
	wins := windowCache{}
	for _, b := range blobsWhere(`raw=1 AND status IN ('queued','scheduled') AND scheduled_for<=? ORDER BY created_at, rowid`, now.Unix()) {
		m.mu.Lock()
		held := now.Before(m.audio.hold[b.PluginID])
		m.mu.Unlock()
		if held || m.windowClosed(b, now, wins) {
			continue
		}
		if m.start(ctx, b, false) {
			return
		}
	}
}

// audioDone paces the lane after a job.
func (m *Manager) audioDone(b *blob, err error, canceled bool) {
	gap := rawGap + time.Duration(rand.Int64N(int64(rawGap)+1))
	m.mu.Lock()
	m.audio.next = m.now().Add(gap)
	var ua ErrUnavailable
	switch {
	case canceled, errors.As(err, &ua):
	case err == nil:
		delete(m.audio.streak, b.PluginID)
	default:
		m.audio.streak[b.PluginID]++
		if m.audio.streak[b.PluginID] >= rawFailStreak {
			delete(m.audio.streak, b.PluginID)
			m.audio.hold[b.PluginID] = m.now().Add(rawHold)
			log.Printf("[downloads] %s: %d download falliti di fila, coda ferma per %s", b.PluginID, rawFailStreak, rawHold)
		}
	}
	m.mu.Unlock()
	time.AfterFunc(gap, m.wake)
}
