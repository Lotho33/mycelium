package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"hash"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// ProxyURLTTL is how long a signed /proxy URL stays valid. A playlist
// re-fetched past it fails and the client resolves the stream again; the
// URLs a playlist hands out are signed afresh each time it is served.
const ProxyURLTTL = 48 * time.Hour

// proxySignKey is the key of the HMAC on /proxy/* URLs, derived from the
// master secret at boot (SetProxySignKey). Empty until then: VerifyProxyURL
// fails closed.
var proxySignKey []byte

// SetProxySignKey installs the signing key, derived from master so it is never
// the same bytes as master's other uses (JWT signing). Call once at startup.
func SetProxySignKey(master []byte) {
	if len(master) == 0 {
		proxySignKey = nil
		return
	}
	m := hmac.New(sha256.New, master)
	m.Write([]byte("mycelium/proxy-url-sig/v2"))
	proxySignKey = m.Sum(nil)
}

// ProxySignEnabled reports whether a signing key has been installed.
func ProxySignEnabled() bool { return len(proxySignKey) > 0 }

// proxySigField encodes one signed field as "<byte length>:<value>\n". The
// length prefix is what makes the canonical string unambiguous: a param value
// read url-decoded can carry a '\n' of its own (a hand-built %0A), and joining
// bare values with '\n' would let such a value move the field boundaries — one
// signed URL then verifies under a different uid/vpn/egr than the one it was
// minted for.
func proxySigField(v string) string {
	return strconv.Itoa(len(v)) + ":" + v + "\n"
}

// proxySigInput is the canonical signed string of a /proxy/* URL: the
// endpoint (last path element) and the security-relevant query params in a
// fixed order, one length-prefixed field per line (no concatenation
// ambiguity), read url-decoded as the handler reads them. The endpoint is
// covered so a URL signed for one handler (a subtitle file, a segment) can't be
// replayed on another (the playlist rewriter, the raw key fetch); uid, the
// playback session token, so it can't be moved onto another session; exp, so it
// doesn't live forever.
func proxySigInput(endpoint string, q url.Values) string {
	var s strings.Builder
	s.Grow(160)
	s.WriteString(proxySigField(endpoint))
	for _, k := range []string{"exp", "data", "origin", "cookies", "xhdr", "vpn", "egr", "sid", "uid"} {
		s.WriteString(proxySigField(q.Get(k)))
	}
	// xsub (external subtitle tracks, fetched server-side) only when present.
	if x := q.Get("xsub"); x != "" {
		s.WriteString(proxySigField("xsub=" + x))
	}
	return s.String()
}

func signProxy(endpoint string, q url.Values) string {
	mac := hmac.New(sha256.New, proxySignKey)
	mac.Write([]byte(proxySigInput(endpoint, q)))
	return hex.EncodeToString(mac.Sum(nil))
}

// AppendProxySig parses rawURL, adds an expiry (ProxyURLTTL from now), signs
// it for its endpoint and returns rawURL with &exp=…&sig=<hex> appended. On a
// parse failure it returns rawURL unchanged — the verify side then rejects
// it, which is the safe outcome.
func AppendProxySig(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	if q.Has("sig") || q.Has("exp") {
		// Re-signing a query copied from a signed request: drop the old pair.
		q.Del("sig")
		q.Del("exp")
		u.RawQuery = q.Encode()
		rawURL = u.String()
	}
	exp := strconv.FormatInt(time.Now().Add(ProxyURLTTL).Unix(), 10)
	q.Set("exp", exp)
	sep := "?"
	if u.RawQuery != "" {
		sep = "&"
	}
	return rawURL + sep + "exp=" + exp + "&sig=" + signProxy(path.Base(u.Path), q)
}

// ProxySigner mints the signatures of the /proxy URLs one playlist hands out.
// Those URLs share every param but their own data (and, for a master's
// variants, the index the signature ignores), so the signed params are read
// once from the query text they carry and the HMAC is reused, instead of each
// line paying for a parse of its URL and a fresh HMAC. One per playlist
// rewrite: the reused HMAC makes it unsafe for concurrent use.
type ProxySigner struct {
	mac  hash.Hash
	exp  string
	tail string // the signed params after endpoint, exp and data, one per line
}

// NewProxySigner reads the signed params from staticQuery: the query text the
// URLs to be signed carry after their data param ("origin=…&cookies=…&uid=…"),
// read exactly the way VerifyProxyURL reads them from a request.
func NewProxySigner(staticQuery string) *ProxySigner {
	// The leading "?" makes a '#' end the query, as it does in a full URL.
	u, err := url.Parse("?" + staticQuery)
	if err != nil {
		u = &url.URL{}
	}
	q := u.Query()
	var s strings.Builder
	s.Grow(96)
	for _, k := range []string{"origin", "cookies", "xhdr", "vpn", "egr", "sid", "uid"} {
		s.WriteString(proxySigField(q.Get(k)))
	}
	// xsub (external subtitle tracks) only when present, as in proxySigInput.
	if x := q.Get("xsub"); x != "" {
		s.WriteString(proxySigField("xsub=" + x))
	}
	return &ProxySigner{
		mac:  hmac.New(sha256.New, proxySignKey),
		exp:  strconv.FormatInt(time.Now().Add(ProxyURLTTL).Unix(), 10),
		tail: s.String(),
	}
}

// Sign returns the "&exp=…&sig=…" pair a rewritten URL of this playlist ends
// with: endpoint and data are the params that differ from line to line.
func (s *ProxySigner) Sign(endpoint, data string) string {
	var in strings.Builder
	in.Grow(len(endpoint) + len(data) + len(s.tail) + 32)
	in.WriteString(proxySigField(endpoint))
	in.WriteString(proxySigField(s.exp))
	in.WriteString(proxySigField(data))
	in.WriteString(s.tail)
	s.mac.Reset()
	s.mac.Write([]byte(in.String()))
	return "&exp=" + s.exp + "&sig=" + hex.EncodeToString(s.mac.Sum(nil))
}

// VerifyProxyURL reports whether q carries a valid, unexpired `sig` for its
// params on endpoint (the request path's last element). Returns false when
// no signing key is configured (fail closed).
func VerifyProxyURL(endpoint string, q url.Values) bool {
	if len(proxySignKey) == 0 {
		return false
	}
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Now().Unix() >= exp {
		return false
	}
	want := signProxy(endpoint, q)
	got := q.Get("sig")
	return subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}
