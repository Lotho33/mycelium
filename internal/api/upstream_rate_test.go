package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mycelium/internal/managers"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newTestMeter() (*rateMeter, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_000_000, 0)}
	return &rateMeter{hosts: map[string]*hostRate{}, now: c.now}, c
}

func TestRateMeter_SingleAndParallel(t *testing.T) {
	m, c := newTestMeter()
	if k := m.kbps("cdn"); k != 0 {
		t.Fatalf("unknown host = %d, want 0", k)
	}
	// 1 MB in 2 s = 4000 kbit/s.
	m.begin("cdn")
	c.advance(2 * time.Second)
	m.add("cdn", 1_000_000)
	m.end("cdn")
	if k := m.kbps("cdn"); k < 3900 || k > 4100 {
		t.Errorf("single fetch = %d kbps, want ~4000", k)
	}

	// Two parallel fetches of 1 MB each over the same 2 s: the line carried
	// 8000 kbit/s, not 4000 each.
	m2, c2 := newTestMeter()
	m2.begin("cdn")
	m2.begin("cdn")
	c2.advance(2 * time.Second)
	m2.add("cdn", 1_000_000)
	m2.add("cdn", 1_000_000)
	m2.end("cdn")
	m2.end("cdn")
	if k := m2.kbps("cdn"); k < 7800 || k > 8200 {
		t.Errorf("parallel = %d kbps, want ~8000", k)
	}
}

func TestRateMeter_IdleKeepsThenStale(t *testing.T) {
	m, c := newTestMeter()
	m.begin("cdn")
	c.advance(time.Second)
	m.add("cdn", 500_000)
	m.end("cdn")
	before := m.kbps("cdn")
	c.advance(time.Minute) // idle: the measure stays
	if k := m.kbps("cdn"); k != before || k == 0 {
		t.Errorf("after idle minute = %d, want %d", k, before)
	}
	c.advance(rateStale)
	if k := m.kbps("cdn"); k != 0 {
		t.Errorf("stale = %d, want 0", k)
	}
}

func TestRateMeter_TracksSlowdown(t *testing.T) {
	m, c := newTestMeter()
	// Fast for a while (8000 kbps), then slow (400 kbps): within a couple
	// of rateTau of slow transfers the rate is close to the slow one.
	for i := 0; i < 20; i++ {
		m.begin("cdn")
		c.advance(time.Second)
		m.add("cdn", 1_000_000)
		m.end("cdn")
	}
	for i := 0; i < 60; i++ {
		m.begin("cdn")
		c.advance(time.Second)
		m.add("cdn", 50_000)
		m.end("cdn")
	}
	if k := m.kbps("cdn"); k > 800 {
		t.Errorf("after slowdown = %d kbps, want < 800", k)
	}
}

func TestRateMeter_TooLittleData(t *testing.T) {
	m, c := newTestMeter()
	m.begin("cdn")
	c.advance(100 * time.Millisecond)
	m.add("cdn", 10_000)
	m.end("cdn")
	if k := m.kbps("cdn"); k != 0 {
		t.Errorf("tiny sample = %d, want 0", k)
	}
}

func TestMeteredTransport_CountsBody(t *testing.T) {
	body := strings.Repeat("x", 200_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		time.Sleep(600 * time.Millisecond)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	m := &rateMeter{hosts: map[string]*hostRate{}, now: time.Now}
	cl := &http.Client{Transport: &meteredTransport{base: http.DefaultTransport, meter: m}}

	resp, err := cl.Get(srv.URL + "/seg.ts")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	if k := m.kbps(host); k <= 0 {
		t.Fatalf("kbps = %d after a 200 KB fetch", k)
	}
	if h := m.hosts[host]; h.active != 0 {
		t.Errorf("active = %d after close", h.active)
	}
	resp, err = cl.Get(srv.URL + "/missing")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if h := m.hosts[host]; h.active != 0 {
		t.Errorf("active = %d after a 404", h.active)
	}
}

const rateTestMaster = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=4500000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"
1080/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=854x480,CODECS="avc1.4d401f,mp4a.40.2"
480/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720
720/index.m3u8
`

func TestParseMasterAndAdvise(t *testing.T) {
	vs := parseMasterVariants([]byte(rateTestMaster))
	if len(vs) != 3 || vs[0].height != 480 || vs[1].height != 720 || vs[2].height != 1080 {
		t.Fatalf("variants = %+v", vs)
	}
	cases := []struct{ kbps, want int }{
		{0, 0},      // unknown
		{300, 480},  // nothing fits: the lowest
		{1100, 480}, // 800k×1.3 = 1040k
		{2700, 720}, // 2M×1.3 = 2600k
		{5000, 720}, // 4.5M×1.3 = 5850k
		{6000, 1080},
	}
	for _, c := range cases {
		if got := adviseHeight(vs, c.kbps); got != c.want {
			t.Errorf("advise(%d) = %d, want %d", c.kbps, got, c.want)
		}
	}
}

func TestProxyUpstreamRateHandler(t *testing.T) {
	uid := "tok-rate-" + t.Name()
	managers.Sessions.Register(uid, &managers.StreamSession{ProfileID: "p", DeviceID: "d"})
	noteSessionMaster(uid, []byte(rateTestMaster))
	host := "cdn-" + t.Name() + ".example"
	noteSessionHost(uid, host)
	upstreamRates.begin(host)
	time.Sleep(600 * time.Millisecond)
	upstreamRates.add(host, 250_000) // ~3300 kbps
	upstreamRates.end(host)

	rec := httptest.NewRecorder()
	ProxyUpstreamRate(rec, httptest.NewRequest("GET", "/proxy/upstream?uid="+uid, nil))
	var got map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if got["kbps"] <= 0 || got["max_height"] != 720 {
		t.Errorf("answer = %v, want kbps>0 and max_height 720", got)
	}

	rec = httptest.NewRecorder()
	setUpstreamRateHeader(rec, host)
	if rec.Header().Get("X-Mycelium-Upstream-Kbps") == "" ||
		!strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "X-Mycelium-Upstream-Kbps") {
		t.Errorf("headers = %v", rec.Header())
	}

	rec = httptest.NewRecorder()
	ProxyUpstreamRate(rec, httptest.NewRequest("GET", "/proxy/upstream?uid=nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown uid = %d, want 404", rec.Code)
	}
}
