package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	tls "github.com/refraction-networking/utls"

	"mycelium/internal/core"
)

// NewPluginHTTPClient returns the *http.Client behind mycelium.network.*:
//   - TLS via uTLS with its standard browser preset, ALPN forced to
//     http/1.1 (the transport has no HTTP/2 when it dials TLS itself);
//   - optional proxy (proxyURL "socks5://host:1080" or "http://host:8888",
//     "" = direct): with one, every connection goes through it and a proxy
//     failure fails the request, never falling back to direct;
//   - per-request deadlines (the plugin's timeout), maxSDKTimeout at most;
//   - on the direct path, the SSRF guard (core.GuardedDialContext): plugins
//     fetch arbitrary URLs, and this keeps them off loopback, link-local and
//     metadata addresses (LAN too with MYCELIUM_PROXY_BLOCK_PRIVATE=1). With
//     a proxy the proxy resolves the target, so no local check applies.
func NewPluginHTTPClient(proxyURL string) *http.Client {
	dial := core.ProxyDialer(proxyURL)
	if proxyURL == "" {
		dial = core.GuardedDialContext(dial)
	}

	dialTLSContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)

		rawConn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		// Chrome spec without h2 in ALPN: an http.Transport with DialTLSContext
		// can't speak HTTP/2.
		spec, err := tls.UTLSIdToSpec(tls.HelloChrome_Auto)
		if err != nil {
			rawConn.Close()
			return nil, err
		}
		for i, ext := range spec.Extensions {
			if alpn, ok := ext.(*tls.ALPNExtension); ok {
				alpn.AlpnProtocols = []string{"http/1.1"}
				spec.Extensions[i] = alpn
				break
			}
		}

		uConn := tls.UClient(rawConn, &tls.Config{ServerName: host}, tls.HelloCustom)
		if err := uConn.ApplyPreset(&spec); err != nil {
			rawConn.Close()
			return nil, err
		}
		if err := uConn.HandshakeContext(ctx); err != nil {
			rawConn.Close()
			return nil, err
		}
		return uConn, nil
	}

	transport := &http.Transport{
		DialContext:           dial, // plain HTTP requests also go through the proxy
		DialTLSContext:        dialTLSContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     false,
	}

	// Every SDK request carries its own deadline (the plugin's timeout, up to
	// maxSDKTimeout): the client-wide one is only a backstop above it.
	return &http.Client{
		Transport:     transport,
		Timeout:       maxSDKTimeout,
		CheckRedirect: preservePOSTOnRedirect,
	}
}

// preservePOSTOnRedirect keeps the method and body across a 3xx on the same
// host: Go's default turns POST into GET on 301/302/303, which breaks
// API-style POSTs. It also reimplements the 10-redirect cap the default
// provides.
//
// A chain that has left the host of the first request, at any hop, is left to the default instead: the Location is
// chosen by the upstream, and replaying the body there — net/http forwards the
// Authorization and Cookie headers with it — would hand the plugin's payload
// and credentials to whoever answers that host, a destination the SSRF guard
// never sees (it checks the dial, not the forwarded headers).
func preservePOSTOnRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	orig := via[0]
	// Every hop, not just the last: on A -> B/one -> B/two the last step stays on
	// one host, but it is B's, and B chose it. The same goes for a way back to A.
	for _, hop := range append(via[1:len(via):len(via)], req) {
		if !strings.EqualFold(hop.URL.Host, orig.URL.Host) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return nil
		}
	}
	switch orig.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		req.Method = orig.Method
		if orig.GetBody != nil {
			body, err := orig.GetBody()
			if err != nil {
				return err
			}
			req.Body = body
			req.ContentLength = orig.ContentLength
		}
		if ct := orig.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
	}
	return nil
}
