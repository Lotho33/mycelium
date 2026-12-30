package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	stddraw "image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	webp "github.com/gen2brain/webp"
	xdraw "golang.org/x/image/draw"

	"mycelium/internal/core"
)

// ─────────────────────────────────────────────────────────────────────────────
// Image proxy — GET /img?u=<base64url upstream URL>
// ─────────────────────────────────────────────────────────────────────────────
//
// Fetches an upstream image once, re-encodes it as WebP at the source's own
// resolution and caches it on disk. imgMaxDimension is only a guard against
// pathological sources. An optional &w=<px> asks for a copy at most that
// wide, rounded up to imgWidthLadder (a few cache entries per image, not one
// per device): a TV box then downloads and decodes a 360 px card instead of
// a 1500 px original. The sized copy is made from the full one when that is
// already cached, so it costs no extra upstream fetch. Conversion
// is lazy (on first request). On failure it serves the original bytes when
// they are a raster image, else redirects to the original URL.

const (
	imgWebPQuality  = 82   // WebP q82 ≈ JPEG q90, smaller
	imgMaxDimension = 2000 // safety cap only
	imgFetchTimeout = 15 * time.Second
	imgSrcReadLimit = 12 << 20 // refuse larger upstreams
	// imgMaxSourcePixels caps the declared source size (image.DecodeConfig, before
	// decoding): a tiny PNG can declare a canvas that takes gigabytes to decode.
	imgMaxSourcePixels = 16_000_000
	imgCacheMaxBytes   = 300 << 20 // then oldest-first sweep
	// imgMaxConversions caps concurrent fetch+decode+encode runs: each can
	// take ~64 MB at imgMaxSourcePixels, and /img is unauthenticated.
	imgMaxConversions = 3
	imgQueueWait      = 10 * time.Second
	// imgTouchAfter: a hit refreshes the entry's mtime (sweep order) at most
	// this often, not on every request.
	imgTouchAfter = 24 * time.Hour
)

// imgWidthLadder: the widths a &w= request is rounded up to. Wider than the
// last one = the full image.
var imgWidthLadder = []int{160, 240, 360, 480, 720, 960, 1280}

// imgWidthBucket maps the w parameter to a ladder width, 0 = full size.
func imgWidthBucket(raw string) int {
	w, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || w <= 0 {
		return 0
	}
	for _, b := range imgWidthLadder {
		if w <= b {
			return b
		}
	}
	return 0
}

var (
	imgConvSem = make(chan struct{}, imgConversions())
	// imgInflight merges concurrent misses for the same cache file: one
	// conversion, the others wait for it and serve its result.
	imgInflightMu sync.Mutex
	imgInflight   = map[string]*imgFlight{}
)

type imgFlight struct {
	done chan struct{}
	out  []byte
}

// imgConversions is how many conversions run at once: imgMaxConversions,
// one on a low-end machine (core.LowEnd), where each conversion takes a
// whole slow core and three would starve the requests being served.
func imgConversions() int {
	if core.LowEnd() {
		return 1
	}
	return imgMaxConversions
}

// ConvertingImages reports whether an image is being converted right now.
func ConvertingImages() bool { return len(imgConvSem) > 0 }

// imgDebug enables the per-request cache hit/store lines.
var imgDebug = os.Getenv("MYCELIUM_DEBUG") == "1"

// imgClient fetches upstream images through the SSRF-guarded dialer (/img
// URLs come from clients and aren't signed). LAN addresses are allowed
// unless MYCELIUM_PROXY_BLOCK_PRIVATE=1.
var imgClient = &http.Client{
	Timeout: imgFetchTimeout,
	Transport: &http.Transport{
		DialContext:         core.GuardedDialContext(nil),
		MaxIdleConns:        20,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	},
}

// init registers a WebP decoder (the standard library has none), so WebP
// sources go through the normal re-encode/cache path.
func init() {
	if err := webp.Dynamic(); err != nil {
		log.Printf("[img] WebP: libwebp di sistema non disponibile, uso la versione WASM (più lenta): %v", err)
	} else {
		log.Printf("[img] WebP: libwebp di sistema")
	}
	image.RegisterFormat("webp", "RIFF????WEBP",
		func(r io.Reader) (image.Image, error) { return webp.Decode(r) },
		func(r io.Reader) (image.Config, error) { return webp.DecodeConfig(r) },
	)
}

var (
	imgCacheDirOnce sync.Once
	imgCacheDir     string
	imgSweepMu      sync.Mutex
	imgLastSweep    time.Time
)

func imageCacheDir() string {
	imgCacheDirOnce.Do(func() {
		imgCacheDir = core.AppPath("data", "imgcache")
		_ = os.MkdirAll(imgCacheDir, 0o755)
	})
	return imgCacheDir
}

// ImageProxy serves an upstream image re-encoded as WebP (see the file
// comment). Unauthenticated: u is a base64url URL.
func ImageProxy(w http.ResponseWriter, r *http.Request) {
	upstream := imgB64Decode(r.URL.Query().Get("u"))
	if pu, err := url.Parse(upstream); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		http.Error(w, "bad u", http.StatusBadRequest)
		return
	}

	// One of our own images (a client resolved a mycelium: URL against a
	// different base): served in-process, never fetched over HTTP from
	// ourselves — see imgSelfTarget.
	upstream, home, away, ok := imgSelfTarget(upstream)
	if !ok {
		http.Error(w, "bad u", http.StatusBadRequest)
		return
	}
	if home != "" {
		serveVersus(w, r, home, away)
		return
	}

	// SVG is not re-encoded: redirect to it.
	if strings.Contains(strings.ToLower(upstream), ".svg") {
		http.Redirect(w, r, upstream, http.StatusFound)
		return
	}

	width := imgWidthBucket(r.URL.Query().Get("w"))
	cacheFile := imgCacheFileW(upstream, width)

	if imgServeCached(w, r, cacheFile, upstream) {
		return
	}

	// One conversion per cache file at a time: a concurrent miss for the same
	// image waits for it instead of fetching and decoding again.
	imgInflightMu.Lock()
	if f, ok := imgInflight[cacheFile]; ok {
		imgInflightMu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
			return
		}
		if f.out != nil {
			imgServeHeaders(w)
			w.Header().Set("Content-Length", strconv.Itoa(len(f.out)))
			_, _ = w.Write(f.out)
			return
		}
		// The conversion the flight was waiting for failed (it may be a
		// prewarm, which has no upstream to answer for): fail open like the
		// leader does below, so the client loads the original itself instead of
		// getting a 502.
		log.Printf("[img] passthrough (flight failed): %s", imgShortURL(upstream))
		http.Redirect(w, r, upstream, http.StatusFound) // fail open
		return
	}
	flight := &imgFlight{done: make(chan struct{})}
	imgInflight[cacheFile] = flight
	imgInflightMu.Unlock()
	defer func() {
		imgInflightMu.Lock()
		delete(imgInflight, cacheFile)
		imgInflightMu.Unlock()
		close(flight.done)
	}()

	select {
	case imgConvSem <- struct{}{}:
		defer func() { <-imgConvSem }()
	case <-time.After(imgQueueWait):
		w.Header().Set("Retry-After", "2")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	case <-r.Context().Done():
		return
	}

	out, srcLen, srcFmt, raw, _, err := imgFetchEncodeW(r, upstream, width)
	if err != nil {
		if raw != nil {
			// Fetched but not re-encodable (animated, AVIF…): serve the bytes ourselves,
			// same-origin, rather than redirect — browsers apply CORS to the redirect.
			// Only bytes that sniff as a raster image, under the sniffed type: /img
			// shares the dashboard's origin, so an upstream HTML body must never be
			// echoed.
			if ct := imgSniffRasterType(raw); ct != "" {
				log.Printf("[img] passthrough-inline (%v): %s", core.RedactURLError(err), imgShortURL(upstream))
				imgSecurityHeaders(w)
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
				_, _ = w.Write(raw)
				return
			}
		}
		// The fetch itself failed: redirect to the original.
		log.Printf("[img] passthrough (%v): %s", core.RedactURLError(err), imgShortURL(upstream))
		http.Redirect(w, r, upstream, http.StatusFound) // fail open
		return
	}

	note := ""
	if e := imgWriteCache(cacheFile, out); e != nil {
		note = " (cache write failed)"
	}

	sized := ""
	if width > 0 {
		sized = fmt.Sprintf(" w%d", width)
	}
	log.Printf("[img] converted %s  %dKB %s -> %dKB webp%s%s",
		imgShortURL(upstream), srcLen/1024, srcFmt, len(out)/1024, sized, note)
	flight.out = out

	imgServeHeaders(w)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	_, _ = w.Write(out)
}

// imgMaxSelfNesting bounds how many /img?u= layers imgSelfTarget unwraps.
const imgMaxSelfNesting = 3

// imgSelfTarget recognises an upstream that is one of mycelium's own images
// by its path alone (the host may be a LAN IP, server_host, a domain, a
// tailnet name…). Fetching those over HTTP would deadlock on imgConvSem: the
// outer /img holds a slot while the inner request waits for one, so a few at
// once exhaust the semaphore and everything answers "busy" after
// imgQueueWait.
//
//   - /img/versus?h=…&a=… → home and away (decoded), for serveVersus.
//   - /img?u=… → unwrapped and checked again, at most imgMaxSelfNesting times.
//
// Anything else comes back as inner, unchanged. ok is false for a URL nested
// deeper than the limit or an unwrapped URL that isn't http(s).
func imgSelfTarget(upstream string) (inner, home, away string, ok bool) {
	for depth := 0; ; depth++ {
		pu, err := url.Parse(upstream)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return "", "", "", false
		}
		q := pu.Query()
		switch {
		case pu.Path == "/img/versus" && q.Get("h") != "" && q.Get("a") != "":
			return upstream, imgB64Decode(q.Get("h")), imgB64Decode(q.Get("a")), true
		case pu.Path == "/img" && q.Get("u") != "":
			if depth >= imgMaxSelfNesting {
				return "", "", "", false
			}
			upstream = imgB64Decode(q.Get("u"))
		default:
			return upstream, "", "", true
		}
	}
}

// imgCacheFile is the disk cache entry of upstream's WebP (shared with the
// prewarm, image_prewarm.go).
func imgCacheFile(upstream string) string { return imgCacheFileW(upstream, 0) }

// imgCacheFileW is the cache entry of the copy at most width px wide (0 =
// full size, the same key as before sizes existed).
func imgCacheFileW(upstream string, width int) string {
	key := fmt.Sprintf("%s|q%d", upstream, imgWebPQuality)
	if width > 0 {
		key += fmt.Sprintf("|w%d", width)
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(imageCacheDir(), hex.EncodeToString(sum[:])+".webp")
}

// imgWriteCache stores out as cacheFile (tmp + rename, so a concurrent read
// never sees a half-written file) and kicks the size sweep.
func imgWriteCache(cacheFile string, out []byte) error {
	tmp := cacheFile + ".tmp" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Rename(tmp, cacheFile)
	core.SafeGo("api/img-cache-sweep", imgCacheSweep)
	return nil
}

// imgServeCached serves cacheFile when present and non-empty.
func imgServeCached(w http.ResponseWriter, r *http.Request, cacheFile, upstream string) bool {
	fi, err := os.Stat(cacheFile)
	if err != nil || fi.Size() == 0 {
		return false
	}
	if now := time.Now(); now.Sub(fi.ModTime()) > imgTouchAfter {
		_ = os.Chtimes(cacheFile, now, now) // keep hot entries out of the sweep
	}
	if imgDebug {
		log.Printf("[img] cache hit %s (%dKB)", imgShortURL(upstream), fi.Size()/1024)
	}
	imgServeHeaders(w)
	http.ServeFile(w, r, cacheFile)
	return true
}

// imgShortURL trims the query and caps the length of a URL for logs.
func imgShortURL(u string) string {
	if p, err := url.Parse(u); err == nil && p.Path != "" {
		u = p.Host + p.Path
	}
	if len(u) > 96 {
		u = u[:93] + "..."
	}
	return u
}

// imgSecurityHeaders keeps whatever /img serves inert on this origin: no
// MIME sniffing and a sandbox CSP.
func imgSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
}

// imgSniffRasterType returns raw's content type when it is a raster image
// (never SVG, which can carry script), else "".
func imgSniffRasterType(raw []byte) string {
	// AVIF: an ISO-BMFF "ftyp" box with an avif/avis brand.
	if len(raw) >= 12 && string(raw[4:8]) == "ftyp" {
		if brand := string(raw[8:12]); brand == "avif" || brand == "avis" {
			return "image/avif"
		}
	}
	ct := http.DetectContentType(raw)
	if strings.HasPrefix(ct, "image/") && !strings.Contains(ct, "svg") {
		return ct
	}
	return ""
}

func imgServeHeaders(w http.ResponseWriter) {
	imgSecurityHeaders(w)
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	w.Header().Set("Access-Control-Allow-Origin", "*")
}

// imgFetchEncode downloads upstream, normalises it to NRGBA (keeping alpha),
// applies the size cap and encodes WebP; it also returns the source length
// and format for logging. rawBody/rawContentType are set only when the fetch
// succeeded but re-encoding failed, so the caller can serve the bytes.
func imgFetchEncode(r *http.Request, upstream string) (out []byte, srcLen int, srcFmt string, rawBody []byte, rawContentType string, err error) {
	return imgFetchEncodeW(r, upstream, 0)
}

// imgFetchEncodeW is imgFetchEncode for a copy at most width px wide (0 =
// full size). The source is the cached full-size WebP when there is one.
func imgFetchEncodeW(r *http.Request, upstream string, width int) (out []byte, srcLen int, srcFmt string, rawBody []byte, rawContentType string, err error) {
	if width > 0 {
		if full, ferr := os.ReadFile(imgCacheFile(upstream)); ferr == nil && len(full) > 0 {
			return imgEncode(full, "", width)
		}
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstream, nil)
	if err != nil {
		return nil, 0, "", nil, "", err
	}
	req.Header.Set("User-Agent", proxyUserAgent)
	req.Header.Set("Accept", "image/webp,image/jpeg,image/png,*/*")

	resp, err := imgClient.Do(req)
	if err != nil {
		return nil, 0, "", nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, 0, "", nil, "", fmt.Errorf("upstream %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, imgSrcReadLimit))
	if err != nil {
		return nil, 0, "", nil, "", err
	}
	return imgEncode(raw, resp.Header.Get("Content-Type"), width)
}

// imgEncode turns source bytes into WebP at most width px wide (0 = only
// the imgMaxDimension guard).
func imgEncode(raw []byte, rawContentType string, width int) (out []byte, srcLen int, srcFmt string, rawBody []byte, rawCT string, err error) {
	srcLen = len(raw)
	maxW := imgMaxDimension
	if width > 0 && width < maxW {
		maxW = width
	}

	// Check the declared dimensions first (see imgMaxSourcePixels).
	if cfg, cfmt, cerr := image.DecodeConfig(bytes.NewReader(raw)); cerr == nil {
		if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > imgMaxSourcePixels {
			return nil, srcLen, "", nil, "", fmt.Errorf("source too large: %dx%d", cfg.Width, cfg.Height)
		}
		// Already WebP and no bigger than we'd scale to: nothing to gain from
		// decoding and encoding it again (sites now ship ready-made WebP
		// variants), only CPU — on a TV box, a lot of it.
		if cfmt == "webp" && cfg.Width <= maxW && cfg.Height <= imgMaxDimension {
			return raw, srcLen, "webp", nil, "", nil
		}
	}

	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, srcLen, "", raw, rawContentType, err // unknown/animated format: caller serves raw
	}
	srcFmt = format

	dst := imgNormalizeW(src, maxW)

	var b bytes.Buffer
	// Method 4: the library's balanced speed/size setting.
	if err := webp.Encode(&b, dst, webp.Options{Quality: imgWebPQuality, Method: 4}); err != nil {
		return nil, srcLen, srcFmt, raw, rawContentType, err
	}
	return b.Bytes(), srcLen, srcFmt, nil, "", nil
}

// imgNormalizeW converts src to *image.NRGBA, scaling it down
// (aspect-preserving, Catmull-Rom) only beyond imgMaxDimension.
// The width is also capped at maxW (≤ imgMaxDimension).
func imgNormalizeW(src image.Image, maxW int) *image.NRGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, 1, 1))
	}

	dw, dh := sw, sh
	if sw > maxW && sh*maxW/sw <= imgMaxDimension {
		dw = maxW
		dh = sh * maxW / sw
		if dh < 1 {
			dh = 1
		}
	} else if sw > imgMaxDimension || sh > imgMaxDimension {
		if sw >= sh {
			dw = imgMaxDimension
			dh = sh * imgMaxDimension / sw
		} else {
			dh = imgMaxDimension
			dw = sw * imgMaxDimension / sh
		}
		if dw < 1 {
			dw = 1
		}
		if dh < 1 {
			dh = 1
		}
	}

	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	if dw == sw && dh == sh {
		stddraw.Draw(dst, dst.Bounds(), src, sb.Min, stddraw.Src)
	} else {
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, sb, xdraw.Src, nil)
	}
	return dst
}

func imgB64Decode(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, " ", "+")
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding, base64.URLEncoding, base64.StdEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return string(b)
		}
	}
	return ""
}

// imgCacheSweep deletes the oldest files once the cache exceeds
// imgCacheMaxBytes (at most once a minute).
func imgCacheSweep() {
	imgSweepMu.Lock()
	defer imgSweepMu.Unlock()
	if time.Since(imgLastSweep) < time.Minute {
		return
	}
	imgLastSweep = time.Now()

	dir := imageCacheDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type ent struct {
		path string
		size int64
		mod  time.Time
	}
	list := make([]ent, 0, len(entries))
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		list = append(list, ent{filepath.Join(dir, e.Name()), fi.Size(), fi.ModTime()})
		total += fi.Size()
	}
	if total <= imgCacheMaxBytes {
		return
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.Before(list[j].mod) })
	for _, e := range list {
		if total <= imgCacheMaxBytes {
			break
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
}
