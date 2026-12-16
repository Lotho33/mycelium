package api

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mycelium/internal/managers"
)

// Real upstream speed, for the player's adaptive bitrate. The pre-buffer
// and the read-ahead put most segments in the warm cache before the player
// asks, so the player times the LAN and picks the top variant, then waits
// whole seconds per segment after a seek on a slow CDN node. The proxy is
// the only one that sees the CDN: every segment fetch (pre-buffer,
// read-ahead, player) goes through a metered transport, and the measured
// rate reaches the player two ways:
//
//   - X-Mycelium-Upstream-Kbps on every segment response, cache hits too;
//   - GET /proxy/upstream?uid=<playback session>: {kbps, max_height}, where
//     max_height is the tallest variant of the session's master that the
//     measured rate carries with a margin (0 = no advice yet).
//
// The rate is per CDN host and counts the time any fetch to it is in flight
// (headers included: a slow cache miss is slowness too), so parallel fetches
// add up instead of each looking half as fast.

const (
	// rateTau: how fast old samples fade (exponential, over transfer time).
	rateTau = 20 * time.Second
	// rateMinBusy / rateMinBytes: below these (decayed) there is no rate.
	rateMinBusy  = 500 * time.Millisecond
	rateMinBytes = 64 << 10
	// rateStale: a host not fetched from for this long has no rate.
	rateStale = 5 * time.Minute
	// rateHeadroom: a variant fits when rate ≥ its BANDWIDTH × this.
	rateHeadroom = 1.3
	rateMaxHosts = 256
	rateMaxUIDs  = 256
)

// hostRate is one CDN host's decayed byte count over its decayed busy time.
type hostRate struct {
	bytes   float64 // decayed
	busy    float64 // decayed seconds with ≥1 fetch in flight
	updated time.Time
	active  int
	since   time.Time // start of the current busy stretch
}

// decay banks the busy time of fetches in flight (a long transfer counts
// while it runs) and ages the counters by it: the window is the last
// rateTau of transfer time, so idle time doesn't erase what was measured
// (rateStale does, by the clock).
func (h *hostRate) decay(now time.Time) {
	if h.active > 0 {
		dt := now.Sub(h.since).Seconds()
		if dt > 0 {
			f := math.Exp(-dt / rateTau.Seconds())
			h.bytes *= f
			h.busy = h.busy*f + dt
		}
		h.since = now
	}
}

type rateMeter struct {
	mu    sync.Mutex
	hosts map[string]*hostRate
	now   func() time.Time
}

var upstreamRates = &rateMeter{hosts: map[string]*hostRate{}, now: time.Now}

func (m *rateMeter) host(name string) *hostRate {
	h := m.hosts[name]
	if h == nil {
		if len(m.hosts) >= rateMaxHosts {
			m.pruneLocked()
		}
		h = &hostRate{}
		m.hosts[name] = h
	}
	return h
}

// pruneLocked drops idle stale hosts (all idle ones if still full).
func (m *rateMeter) pruneLocked() {
	now := m.now()
	for k, h := range m.hosts {
		if h.active == 0 && now.Sub(h.updated) > rateStale {
			delete(m.hosts, k)
		}
	}
	if len(m.hosts) >= rateMaxHosts {
		for k, h := range m.hosts {
			if h.active == 0 {
				delete(m.hosts, k)
			}
		}
	}
}

func (m *rateMeter) begin(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	h := m.host(name)
	h.decay(now)
	h.updated = now
	if h.active == 0 {
		h.since = now
	}
	h.active++
}

func (m *rateMeter) add(name string, n int) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.host(name)
	now := m.now()
	h.decay(now)
	h.updated = now
	h.bytes += float64(n)
}

func (m *rateMeter) end(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.host(name)
	now := m.now()
	h.decay(now)
	h.updated = now
	if h.active > 0 {
		h.active--
	}
}

// kbps is the host's measured rate in kbit/s, 0 when not known.
func (m *rateMeter) kbps(name string) int {
	if name == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hosts[name]
	if h == nil {
		return 0
	}
	now := m.now() // updated stays the last fetch activity
	if h.active == 0 && now.Sub(h.updated) > rateStale {
		return 0
	}
	h.decay(now)
	if h.busy < rateMinBusy.Seconds() || h.bytes < rateMinBytes {
		return 0
	}
	return int(h.bytes * 8 / h.busy / 1000)
}

// meteredTransport counts a segment client's traffic per host.
type meteredTransport struct {
	base  http.RoundTripper
	meter *rateMeter
}

func (t *meteredTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	t.meter.begin(host)
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		t.meter.end(host)
		return resp, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// An error page says nothing about the line; its wait does, a bit,
		// but a 404 storm would read as a dead CDN. Count neither.
		t.meter.end(host)
		return resp, nil
	}
	resp.Body = &meteredBody{rc: resp.Body, host: host, meter: t.meter}
	return resp, nil
}

// CloseIdleConnections keeps http.Client.CloseIdleConnections working.
func (t *meteredTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

type meteredBody struct {
	rc    io.ReadCloser
	host  string
	meter *rateMeter
	once  sync.Once
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	b.meter.add(b.host, n)
	if err != nil {
		b.done()
	}
	return n, err
}

func (b *meteredBody) Close() error {
	b.done()
	return b.rc.Close()
}

func (b *meteredBody) done() { b.once.Do(func() { b.meter.end(b.host) }) }

func metered(rt http.RoundTripper) http.RoundTripper {
	return &meteredTransport{base: rt, meter: upstreamRates}
}

// ─── per playback session ───────────────────────────────────────────────────

// hlsVariant is one #EXT-X-STREAM-INF of a master.
type hlsVariant struct {
	bandwidth int // bit/s
	height    int // 0 = not declared
}

type sessionRate struct {
	host     string
	variants []hlsVariant // by bandwidth, ascending
	at       time.Time
}

var (
	sessRateMu sync.Mutex
	sessRates  = map[string]*sessionRate{}
)

func sessionRateEntry(uid string) *sessionRate {
	s := sessRates[uid]
	if s == nil {
		if len(sessRates) >= rateMaxUIDs {
			cut := time.Now().Add(-rateStale)
			for k, v := range sessRates {
				if v.at.Before(cut) {
					delete(sessRates, k)
				}
			}
			if len(sessRates) >= rateMaxUIDs {
				sessRates = map[string]*sessionRate{}
			}
		}
		s = &sessionRate{}
		sessRates[uid] = s
	}
	s.at = time.Now()
	return s
}

// noteSessionHost records the CDN host a session's main segments come from.
func noteSessionHost(uid, host string) {
	if uid == "" || host == "" {
		return
	}
	sessRateMu.Lock()
	sessionRateEntry(uid).host = host
	sessRateMu.Unlock()
}

// noteSessionMaster records a session's variants from its master playlist.
func noteSessionMaster(uid string, master []byte) {
	if uid == "" {
		return
	}
	vs := parseMasterVariants(master)
	if len(vs) == 0 {
		return
	}
	sessRateMu.Lock()
	sessionRateEntry(uid).variants = vs
	sessRateMu.Unlock()
}

func parseMasterVariants(master []byte) []hlsVariant {
	var out []hlsVariant
	for _, line := range strings.Split(string(master), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		var v hlsVariant
		for _, attr := range splitAttrs(line[len("#EXT-X-STREAM-INF:"):]) {
			k, val, ok := strings.Cut(attr, "=")
			if !ok {
				continue
			}
			switch strings.ToUpper(strings.TrimSpace(k)) {
			case "BANDWIDTH":
				v.bandwidth, _ = strconv.Atoi(strings.TrimSpace(val))
			case "RESOLUTION":
				if _, h, ok := strings.Cut(strings.ToLower(val), "x"); ok {
					v.height, _ = strconv.Atoi(strings.TrimSpace(h))
				}
			}
		}
		if v.bandwidth > 0 {
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].bandwidth < out[j].bandwidth })
	return out
}

// splitAttrs splits an attribute list on commas outside quotes.
func splitAttrs(s string) []string {
	var out []string
	quoted, start := false, 0
	for i, c := range s {
		switch c {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// adviseHeight is the tallest variant the rate carries with headroom; the
// lowest one when none does; 0 when it can't tell.
func adviseHeight(vs []hlsVariant, kbps int) int {
	if kbps <= 0 || len(vs) == 0 {
		return 0
	}
	best := 0
	for _, v := range vs {
		if v.height > 0 && float64(v.bandwidth)*rateHeadroom <= float64(kbps)*1000 && v.height > best {
			best = v.height
		}
	}
	if best == 0 {
		for _, v := range vs { // ascending: the lowest with a height
			if v.height > 0 {
				return v.height
			}
		}
	}
	return best
}

// setUpstreamRateHeader adds X-Mycelium-Upstream-Kbps when the host's rate
// is known. Called before the response's headers are written.
func setUpstreamRateHeader(w http.ResponseWriter, host string) {
	k := upstreamRates.kbps(host)
	if k <= 0 {
		return
	}
	w.Header().Set("X-Mycelium-Upstream-Kbps", strconv.Itoa(k))
	w.Header().Set("Access-Control-Expose-Headers", "X-Mycelium-Upstream-Kbps")
}

// ProxyUpstreamRate answers GET /proxy/upstream?uid=…: the measured rate of
// the session's CDN host and the advised top height. The uid is the
// playback session's token (the same one in every proxied URL).
func ProxyUpstreamRate(w http.ResponseWriter, r *http.Request) {
	uid := r.URL.Query().Get("uid")
	if uid == "" {
		http.Error(w, "uid richiesto", http.StatusBadRequest)
		return
	}
	if _, ok := managers.Sessions.Get(uid); !ok {
		http.Error(w, "sessione sconosciuta", http.StatusNotFound)
		return
	}
	sessRateMu.Lock()
	var host string
	var vs []hlsVariant
	if s := sessRates[uid]; s != nil {
		host, vs = s.host, s.variants
	}
	sessRateMu.Unlock()
	k := upstreamRates.kbps(host)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_ = json.NewEncoder(w).Encode(map[string]int{
		"kbps":       k,
		"max_height": adviseHeight(vs, k),
	})
}
