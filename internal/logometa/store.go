package logometa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	webp "github.com/gen2brain/webp"

	"mycelium/internal/core"
)

// Measured logos are kept in memory and saved to data/logo_meta.json. A URL
// nobody has measured yet is queued and measured by a couple of background
// workers; Lookup never blocks on the network or the disk (beyond the first
// load of the file).

const (
	okTTL      = 30 * 24 * time.Hour
	failTTL    = 6 * time.Hour // fetch/decode failed: try again later
	unsupTTL   = 30 * 24 * time.Hour
	maxEntries = 20000

	queueSize    = 512
	fetchTimeout = 15 * time.Second
	// maxSourceBytes / maxSourcePixels: a logo bigger than this is refused
	// (the pixel cap is checked on the declared size, before decoding).
	maxSourceBytes  = 8 << 20
	maxSourcePixels = 16_000_000
	// The same for a background. The usual 1280x720 file is under 400 KB; an
	// original would cost ten times the work for six averages.
	maxBackdropBytes  = 1 << 20
	maxBackdropPixels = 1920 * 1088

	saveEvery = 30 * time.Second
	// holdCheck: how often work on hold looks whether it can go on.
	holdCheck = 2 * time.Second

	// metaVersion: raised when Analyze measures something new. Older entries
	// are served as they are and measured again, a few at a time.
	metaVersion = 1

	// backdropKey prefixes the entries of background pictures.
	backdropKey = "bg|"
	userAgent   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

type entry struct {
	Meta
	Backdrop *Backdrop `json:"bg,omitempty"` // entries under backdropKey only
	Version  int       `json:"v,omitempty"`
	Retry    int64     `json:"rt,omitempty"` // last failed attempt to measure an old entry again

	At   int64  `json:"at"`             // unix seconds of the measurement
	Fail string `json:"fail,omitempty"` // why it could not be measured
}

func (e *entry) expired(now time.Time) bool {
	ttl := okTTL
	switch {
	case e.Fail == errUnsupported.Error():
		ttl = unsupTTL
	case e.Fail != "":
		ttl = failTTL
	}
	return now.Sub(time.Unix(e.At, 0)) > ttl
}

var errUnsupported = errors.New("unsupported format")

var (
	mu      sync.RWMutex
	entries map[string]*entry
	pending = map[string]bool{}
	dirty   bool
	// Forget starts a new generation: work that began before the wipe (queued
	// or in flight) is dropped instead of writing back what was removed.
	generation uint64

	startOnce sync.Once
	queue     chan queueItem
	// slow: backgrounds and logos measured by an older version, taken only when
	// no new logo is waiting.
	slow chan queueItem

	// Busy reports that the server has better things to do (somebody is
	// watching, images are being converted): slow work waits, on a low-end
	// machine new logos too. Set it before the first Lookup.
	Busy = func() bool { return false }

	// slowPause: between two jobs of the slow queue, so that measuring a whole
	// home's backgrounds (or the logos of an old file again) is spread over
	// minutes.
	slowPause = 2 * time.Second

	// Overridable in tests. The goroutines read these under mu.
	// storePath "" = memory only (tests never touch data/).
	storePath = func() string {
		if testing.Testing() {
			return ""
		}
		return core.AppPath("data", "logo_meta.json")
	}
	fetch         = fetchImage
	fetchBackdrop = fetchBackdropImage
	now           = time.Now
	lowEnd        = core.LowEnd
)

func init() {
	// The standard library has no WebP decoder (image_proxy registers the
	// same one; the first match wins, either is fine).
	image.RegisterFormat("webp", "RIFF????WEBP",
		func(r io.Reader) (image.Image, error) { return webp.Decode(r) },
		func(r io.Reader) (image.Config, error) { return webp.DecodeConfig(r) },
	)
}

// Lookup returns the measurements of the logo at raw (a logo_url as plugins
// return it). When there are none yet, it queues the URL and returns false:
// a later call finds them.
func Lookup(raw string) (Meta, bool) {
	u := SourceURL(raw)
	if u == "" {
		return Meta{}, false
	}
	start()
	mu.RLock()
	e := entries[u]
	mu.RUnlock()
	if e != nil && !e.expired(now()) {
		if e.Fail == "" && e.Version < metaVersion && now().Sub(time.Unix(e.Retry, 0)) > failTTL {
			enqueue(u, slow)
		}
		return e.Meta, e.Fail == ""
	}
	enqueue(u, queue)
	return Meta{}, false
}

// LookupBackdrop is Lookup for a title's background picture. A low-end machine
// never measures one: a background costs several times a logo, and clients
// decide nearly the same from the contour and their gradient alone.
func LookupBackdrop(raw string) (*Backdrop, bool) {
	u := SourceURL(raw)
	if u == "" {
		return nil, false
	}
	u = backdropKey + u
	start()
	mu.RLock()
	e := entries[u]
	mu.RUnlock()
	if e != nil && !e.expired(now()) {
		return e.Backdrop, e.Backdrop != nil
	}
	if !lowEnd() {
		enqueue(u, slow)
	}
	return nil, false
}

func start() {
	startOnce.Do(func() {
		load()
		queue = make(chan queueItem, queueSize)
		slow = make(chan queueItem, queueSize)
		core.SafeGo("logometa/worker", worker)
		core.SafeGo("logometa/saver", saver)
	})
}

// queueItem carries the generation of the moment the URL was queued: a URL
// that waited in the queue across a Forget() is dropped instead of being
// fetched (and saved) after the wipe.
type queueItem struct {
	url string
	gen uint64
}

func enqueue(u string, q chan queueItem) {
	mu.Lock()
	if pending[u] {
		mu.Unlock()
		return
	}
	pending[u] = true
	gen := generation
	mu.Unlock()
	select {
	case q <- queueItem{url: u, gen: gen}:
	default:
		// Full: drop it, the next response asking for it queues it again.
		mu.Lock()
		delete(pending, u)
		mu.Unlock()
	}
}

// onHold tells which queues wait: see Busy.
func onHold(busy, lowEnd bool) (fresh, old bool) { return busy && lowEnd, busy }

// worker does every measurement, one at a time: only one picture is ever
// decoded in memory.
func worker() {
	run := func(item queueItem) {
		// One bad logo must not end this goroutine (SafeGo would not restart
		// it and the whole queue would stall) nor leave the URL pending.
		defer core.Guard("logometa/measure " + shortURL(item.url))
		measure(item.url, item.gen)
	}
	var slowAt time.Time
	for {
		fresh, old := queue, slow
		var recheck <-chan time.Time
		mu.RLock()
		low := lowEnd
		mu.RUnlock()
		holdFresh, holdOld := onHold(Busy(), low())
		if wait := time.Until(slowAt); wait > 0 {
			holdOld, recheck = true, time.After(wait)
		} else if holdOld {
			recheck = time.After(holdCheck)
		}
		// A nil channel is never ready.
		if holdFresh {
			fresh = nil
		}
		if holdOld {
			old = nil
		}
		select {
		case item := <-fresh:
			run(item)
			continue
		default:
		}
		select {
		case item := <-fresh:
			run(item)
		case item := <-old:
			run(item)
			slowAt = time.Now().Add(slowPause)
		case <-recheck:
		}
	}
}

// drainQueue empties the queues so pre-wipe URLs stop taking a buffer slot:
// the workers would drop them by generation too, just later. A URL queued
// while draining loses its pending mark (a duplicated measurement at worst,
// never one dropped for good).
func drainQueue() {
	for {
		select {
		case item := <-queue:
			unqueue(item)
		case item := <-slow:
			unqueue(item)
		default:
			return
		}
	}
}

func unqueue(item queueItem) {
	mu.Lock()
	delete(pending, item.url)
	mu.Unlock()
}

func measure(u string, queuedGen uint64) {
	e := &entry{At: now().Unix(), Version: metaVersion}
	// The entry is written even when a decoder panics on malformed input (a
	// colour oksvg cannot parse, an animation with no frame): the worker's
	// Guard would only log it, and without an entry every response carrying
	// the logo queues the URL again, downloads it again and panics again. It
	// becomes a negative entry, remembered for failTTL like any decode error.
	// Pending is cleared too: a URL left pending is dropped by enqueue for good.
	gen := queuedGen
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[logometa] %s: panic while measuring: %v\n%s", shortURL(u), r, debug.Stack())
			e.Fail = "panic"
		}
		mu.Lock()
		if gen == generation { // wiped meanwhile: the measurement is not kept
			// A logo that could be measured once keeps those numbers when the new
			// attempt fails.
			if old := entries[u]; e.Fail != "" && old != nil && old.Fail == "" && !old.expired(now()) {
				kept := *old
				kept.Retry = e.At
				e = &kept
			}
			entries[u] = e
			dirty = true
			if len(entries) > maxEntries {
				evictOldest()
			}
		}
		delete(pending, u)
		mu.Unlock()
	}()
	// A separate variable: gen is the generation the write-back defer compares
	// with, and it has to stay the one the URL was queued under.
	mu.RLock()
	curGen, get, getBackdrop := generation, fetch, fetchBackdrop
	mu.RUnlock()
	if curGen != queuedGen { // wiped while this URL waited in the queue
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	src, isBackdrop := strings.CutPrefix(u, backdropKey)
	if isBackdrop {
		get = getBackdrop
	}
	img, err := get(ctx, src)
	cancel()
	if err != nil {
		e.Fail = err.Error()
		if !errors.Is(err, errUnsupported) {
			log.Printf("[logometa] %s: %v", shortURL(u), core.RedactURLError(err))
		}
	} else if isBackdrop {
		if e.Backdrop = AnalyzeBackdrop(img); e.Backdrop == nil {
			e.Fail = "picture too small"
		}
	} else {
		e.Meta = Analyze(img)
	}
}

// evictOldest drops the oldest tenth of the entries. mu held.
func evictOldest() {
	type kv struct {
		k  string
		at int64
	}
	all := make([]kv, 0, len(entries))
	for k, e := range entries {
		all = append(all, kv{k, e.At})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at < all[j].at })
	for _, x := range all[:len(all)/10+1] {
		delete(entries, x.k)
	}
}

// ── source URL ──────────────────────────────────────────────────────────────

// legacySuffix matches the "|norm_w|norm_h|dark" some plugins append to
// logo_url (from mycelium.image.analyze_logo).
var legacySuffix = regexp.MustCompile(`\|\d+\|\d+\|[01]$`)

// SourceURL returns the URL measured for a logo_url, or "" when there is
// nothing to measure. A legacy "|w|h|dark" suffix is dropped. The URL is
// measured as the plugin gave it: the core knows no image host. SVG logos
// are measured on a raster drawn here (svg.go).
func SourceURL(raw string) string {
	u := strings.TrimSpace(legacySuffix.ReplaceAllString(strings.TrimSpace(raw), ""))
	if u == "" || len(u) > 2048 {
		return ""
	}
	pu, err := url.Parse(u)
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		return ""
	}
	return u
}

// ── fetch ───────────────────────────────────────────────────────────────────

var client = &http.Client{
	Timeout: fetchTimeout,
	Transport: &http.Transport{
		DialContext:         core.GuardedDialContext(nil),
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	},
}

func fetchImage(ctx context.Context, u string) (image.Image, error) {
	raw, err := download(ctx, u, maxSourceBytes)
	if err != nil {
		return nil, err
	}
	return decode(raw)
}

func fetchBackdropImage(ctx context.Context, u string) (image.Image, error) {
	raw, err := download(ctx, u, maxBackdropBytes)
	if err != nil {
		return nil, err
	}
	// Raster only: nobody draws an SVG as background.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, errUnsupported
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxBackdropPixels {
		return nil, fmt.Errorf("background too large to measure: %dx%d", cfg.Width, cfg.Height)
	}
	return decode(raw)
}

func download(ctx context.Context, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "image/webp,image/png,image/jpeg,*/*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream %d", resp.StatusCode)
	}
	tooBig := fmt.Errorf("image over %d MB", limit>>20)
	if resp.ContentLength > limit {
		return nil, tooBig
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, tooBig
	}
	return raw, nil
}

func decode(raw []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		if looksLikeSVG(raw) {
			return rasterizeSVG(raw)
		}
		// AVIF, HTML…: nothing this package can measure.
		return nil, errUnsupported
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxSourcePixels {
		return nil, fmt.Errorf("image too large: %dx%d", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	return img, nil
}

func shortURL(u string) string {
	u = strings.TrimPrefix(u, backdropKey)
	if p, err := url.Parse(u); err == nil {
		u = p.Host + p.Path
	}
	if len(u) > 96 {
		u = u[:93] + "..."
	}
	return u
}

// ── persistence ─────────────────────────────────────────────────────────────

func load() {
	mu.Lock()
	defer mu.Unlock()
	entries = map[string]*entry{}
	if storePath() == "" {
		return
	}
	data, err := os.ReadFile(storePath())
	if err != nil {
		return
	}
	if err := json.Unmarshal(data, &entries); err != nil || entries == nil {
		log.Printf("[logometa] %s unreadable, starting empty: %v", storePath(), err)
		entries = map[string]*entry{}
	}
}

func saver() {
	t := time.NewTicker(saveEvery)
	defer t.Stop()
	for range t.C {
		save()
	}
}

// save writes the entries when they changed (tmp + rename). A failed save
// sets dirty again, so it is retried on the next tick.
func save() {
	mu.Lock()
	if !dirty {
		mu.Unlock()
		return
	}
	// Only the snapshot is taken under the lock: serialising 20000 entries
	// costs tens of ms and Lookup — one call per logo per response — needs the
	// lock just for a map read. The entries are never modified once stored, so
	// copying the pointers is enough, and a map copy keeps the object format
	// load() reads back.
	snap := make(map[string]*entry, len(entries))
	for u, e := range entries {
		snap[u] = e
	}
	// Cleared here, under the same lock as the snapshot: a measurement that
	// lands while the file is written sets it again and is saved next time.
	dirty = false
	// The generation this snapshot belongs to (see the check before the
	// rename): a Forget() while the file is written invalidates it.
	gen, path := generation, storePath
	mu.Unlock()
	data, err := json.Marshal(snap)
	p := path()
	if err == nil && p == "" {
		return
	}
	if err == nil {
		err = os.MkdirAll(filepath.Dir(p), 0o755)
	}
	if err == nil {
		tmp := p + ".tmp"
		if err = os.WriteFile(tmp, data, 0o644); err == nil {
			// A Forget() during the write dropped this snapshot: renaming it
			// would put back on disk what the wipe just removed. dirty is set
			// again by Forget, so the (now empty) entries are saved next tick.
			mu.Lock()
			stale := gen != generation
			mu.Unlock()
			if stale {
				_ = os.Remove(tmp)
				return
			}
			err = os.Rename(tmp, p)
		}
		if err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err != nil {
		log.Printf("[logometa] save: %v", err)
		mu.Lock()
		dirty = true
		mu.Unlock()
	}
}

// Forget drops every measurement (factory reset / wipe).
func Forget() {
	start()
	mu.Lock()
	entries = map[string]*entry{}
	pending = map[string]bool{} // queued or in-flight URLs may be measured again
	generation++
	dirty = true
	mu.Unlock()
	drainQueue()
	if p := storePath(); p != "" {
		_ = os.Remove(p)
		_ = os.Remove(p + ".tmp") // a save() interrupted halfway
	}
}

// Put records m for the logo at raw as if it had just been measured (for
// tests of the packages that read the measurements).
func Put(raw string, m Meta) {
	u := SourceURL(raw)
	if u == "" {
		return
	}
	start()
	mu.Lock()
	entries[u] = &entry{Meta: m, At: now().Unix(), Version: metaVersion}
	mu.Unlock()
}

// PutBackdrop is Put for a background picture.
func PutBackdrop(raw string, b Backdrop) {
	u := SourceURL(raw)
	if u == "" {
		return
	}
	start()
	mu.Lock()
	entries[backdropKey+u] = &entry{Backdrop: &b, At: now().Unix(), Version: metaVersion}
	mu.Unlock()
}
