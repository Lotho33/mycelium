package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"os"
	"strings"
	"time"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// Upstream fetches (HLS playlists, segments, keys) go out through a plain
// net/http transport — or, when an optional browser service is configured
// (MYCELIUM_BROWSER_URL, see internal/managers/browser_client.go), through
// its POST /v1/fetch relay, so they leave from the same HTTP client the
// service used to resolve the stream. mycelium keeps all the caching /
// dedup / retry / content sniffing either way; only the wire hop moves.
//
// MYCELIUM_HTTP_PROFILE=standard forces the direct path even with a browser
// service configured — for debugging. The dashboard setting http_profile
// ("standard") does the same. Either one is enough: the env var cannot turn
// off a "standard" saved from the dashboard.
func httpProfileStandard() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MYCELIUM_HTTP_PROFILE")), "standard") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(managers.Settings.GetString("http_profile", "")), "standard")
}

// relayEnabled reports whether upstream fetches go through the browser
// service's /v1/fetch relay.
func relayEnabled() bool {
	return managers.BrowserClient() != nil && !httpProfileStandard()
}

// compatUA is the User-Agent of the direct path (the relay picks its own).
// buildProxyRequest forces it unless a session cookie (cf_clearance) or the
// X-Force-User-Agent sentinel pins the captured one.
const compatUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

// upstreamTransportOpts carries the connection-pool / timeout knobs for the
// direct net/http transport. The relay path uses its own shared client.
type upstreamTransportOpts struct {
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	IdleConnTimeout       time.Duration
	ResponseHeaderTimeout time.Duration
}

// stdTransport is the net/http transport for the direct path.
func stdTransport(opts upstreamTransportOpts) *nethttp.Transport {
	return &nethttp.Transport{
		MaxIdleConns:          opts.MaxIdleConns,
		MaxIdleConnsPerHost:   opts.MaxIdleConnsPerHost,
		IdleConnTimeout:       opts.IdleConnTimeout,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		ForceAttemptHTTP2:     true,
		// Every request to a host shares one HTTP/2 connection: a connection
		// stalled at the TCP level (loss, then exponential backoff) would hold
		// all of them. Ping it when it goes quiet and drop it if it doesn't
		// answer.
		HTTP2: &nethttp.HTTP2Config{
			SendPingTimeout: 10 * time.Second,
			PingTimeout:     5 * time.Second,
		},
	}
}

// freshConnHeader is an internal marker (never sent upstream) asking for a
// new connection instead of a pooled one: set on a retry after a stall,
// since the pooled HTTP/2 connection may be the thing stuck.
const freshConnHeader = "X-Mycelium-Fresh-Conn"

// directTransport is the plain net/http path. It strips the internal
// markers (pinUAHeader: the UA is kept as-is here anyway) and serves a
// freshConnHeader request on a one-off connection.
type directTransport struct{ t *nethttp.Transport }

func (d directTransport) RoundTrip(req *nethttp.Request) (*nethttp.Response, error) {
	fresh := req.Header.Get(freshConnHeader) != ""
	if fresh || req.Header.Get(pinUAHeader) != "" {
		req = req.Clone(req.Context())
		req.Header.Del(pinUAHeader)
		req.Header.Del(freshConnHeader)
	}
	if !fresh {
		return d.t.RoundTrip(req)
	}
	// Drop the pooled connections that are idle (the stalled request was
	// cancelled, so a stuck connection usually is), then dial a connection of
	// its own that closes with the response.
	d.t.CloseIdleConnections()
	ft := d.t.Clone()
	ft.DisableKeepAlives = true
	resp, err := ft.RoundTrip(req)
	if err != nil {
		ft.CloseIdleConnections()
	}
	return resp, err
}

// newUpstreamTransport builds the transport for direct (non-proxied) upstream
// fetches: plain net/http (DNS via core.CFDialContext, SSRF-guarded), or the
// browser service's relay when one is configured.
func newUpstreamTransport(opts upstreamTransportOpts) nethttp.RoundTripper {
	if !relayEnabled() {
		t := stdTransport(opts)
		// SSRF guard on the direct path (the relay checks in RoundTrip; a proxy
		// resolves the target itself).
		t.DialContext = core.GuardedDialContext(core.CFDialContext)
		return directTransport{t}
	}
	return &relayRoundTripper{headerTimeout: opts.ResponseHeaderTimeout}
}

// newUpstreamProxyTransport builds a transport whose every fetch is routed through
// proxyURL (e.g. socks5://proxy:1080). On the direct path core.ProxyDialer
// never falls back to a direct connection, so a request fails rather than
// leaking around a down proxy; on the relay path the proxy is handed to the
// browser service.
func newUpstreamProxyTransport(proxyURL string, opts upstreamTransportOpts) nethttp.RoundTripper {
	if !relayEnabled() {
		t := stdTransport(opts)
		t.DialContext = core.ProxyDialer(proxyURL)
		return directTransport{t}
	}
	return &relayRoundTripper{proxyURL: proxyURL, headerTimeout: opts.ResponseHeaderTimeout}
}

// ─── browser-service relay ──────────────────────────────────────────────────

// relayFetchClient talks to the browser service's /v1/fetch — a plain
// internal call. No client Timeout: the wrapping proxy http.Client bounds the
// whole round-trip. In Docker the service is a container name, which only
// the container engine's DNS knows (the process-wide resolver asks public
// servers), as in managers.ConnectBrowserClient.
var relayFetchClient = &nethttp.Client{
	Transport: &nethttp.Transport{
		DialContext:         relayDialer().DialContext,
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	},
}

func relayDialer() *net.Dialer {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if os.Getenv("MYCELIUM_DOCKER") == "1" {
		d.Resolver = &net.Resolver{PreferGo: true}
	}
	return d
}

// relayRoundTripper turns an outbound upstream GET into a POST to the browser
// service's /v1/fetch. All caching / dedup / retry stays in proxy.go; this
// only swaps how the bytes come off the wire.
type relayRoundTripper struct {
	proxyURL string // "" = direct
	// headerTimeout mirrors the direct transport's ResponseHeaderTimeout: the
	// relay answers only once upstream has, so a stalled upstream fails this
	// attempt (and proxy.go retries) instead of holding it to the client
	// Timeout. 0 = none.
	headerTimeout time.Duration
}

// hop-by-hop + headers the relay's own HTTP client manages.
var relayDropHeaders = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-connection": true,
	"transfer-encoding": true, "upgrade": true, "host": true,
	"accept-encoding": true,
}

func (t *relayRoundTripper) RoundTrip(req *nethttp.Request) (*nethttp.Response, error) {
	// Defence in depth: refuse to hand the browser service a target that
	// resolves to a blocked address, whatever its own guard does. With an
	// egress proxy the proxy resolves and connects the target itself, so the
	// guard must be the proxied one (same as the direct proxied path).
	if err := core.CheckEgressURL(req.Context(), req.URL.String(), t.proxyURL != ""); err != nil {
		return nil, fmt.Errorf("browser relay: %w", err)
	}
	bc := managers.BrowserClient()
	if bc == nil {
		// Unconfigured from the dashboard after this transport was built.
		return nil, fmt.Errorf("browser relay: browser service not configured")
	}

	// Keep the request's User-Agent only when a session cookie (cf_clearance)
	// is riding along — it's bound to that UA. Otherwise drop it (and its
	// client-hints) so the relay's HTTP client supplies a set consistent
	// with its own.
	keepUA := strings.Contains(req.Header.Get("Cookie"), "cf_clearance") || req.Header.Get(pinUAHeader) != ""

	hdr := make(map[string]string, len(req.Header))
	for k, vs := range req.Header {
		lk := strings.ToLower(k)
		if len(vs) == 0 || relayDropHeaders[lk] || lk == strings.ToLower(pinUAHeader) || lk == strings.ToLower(freshConnHeader) {
			continue
		}
		if !keepUA && (lk == "user-agent" || strings.HasPrefix(lk, "sec-ch-ua")) {
			continue
		}
		hdr[k] = vs[0]
	}

	timeoutMs := int64(120000)
	if dl, ok := req.Context().Deadline(); ok {
		if ms := time.Until(dl).Milliseconds(); ms > 0 {
			timeoutMs = ms
		}
	}

	payload := map[string]any{
		"url":        req.URL.String(),
		"headers":    hdr,
		"timeout_ms": timeoutMs,
		// mycelium already threads the upstream Cookie via buildProxyRequest.
		"use_jar": false,
	}
	if t.proxyURL != "" {
		payload["proxy_url"] = t.proxyURL
	}
	if req.Header.Get(freshConnHeader) != "" {
		// The relay rebuilds its pooled client for this egress (older relays
		// ignore the field).
		payload["fresh_conn"] = true
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	fReq, err := nethttp.NewRequestWithContext(req.Context(), nethttp.MethodPost, bc.BaseURL()+"/v1/fetch", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	fReq.Header.Set("Content-Type", "application/json")
	bc.ApplyAuth(fReq)

	cancel := context.CancelFunc(func() {})
	var timer *time.Timer
	if t.headerTimeout > 0 {
		var ctx context.Context
		ctx, cancel = context.WithCancel(fReq.Context())
		fReq = fReq.WithContext(ctx)
		timer = time.AfterFunc(t.headerTimeout, cancel)
	}
	resp, err := relayFetchClient.Do(fReq)
	if timer != nil && !timer.Stop() {
		// Fired: the attempt was cancelled waiting for headers.
		if err == nil {
			resp.Body.Close()
		}
		cancel()
		if req.Context().Err() == nil {
			return nil, fmt.Errorf("browser relay: no response headers within %s", t.headerTimeout)
		}
		return nil, req.Context().Err()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	// The context must outlive Do while the body streams.
	resp.Body = cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	// The relay already mirrored the upstream status, streamed the body, and
	// stripped content-encoding/length — hand it straight back.
	resp.Request = req
	return resp, nil
}

// cancelOnClose releases a per-attempt context once the body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
