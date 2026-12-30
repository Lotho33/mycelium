package pileus

// gRPC-web bridge — no external dependencies.
//
// The browser cannot use native gRPC (HTTP/2 binary framing). This file
// implements the gRPC-web protocol: accept HTTP/1.1 from the browser, forward
// as HTTP/2 gRPC to the local gRPC server, then re-encode the response
// (appending trailers as a special frame) before sending back to the browser.
//
// gRPC-web framing is identical to gRPC for DATA frames:
//   [0x00][4-byte-BE-length][protobuf-bytes]
// Trailers are sent as an extra body frame with flag 0x80:
//   [0x80][4-byte-BE-length][key: value\r\n...]

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"

	"mycelium/internal/core"
)

var (
	grpcH2Client   *http.Client
	grpcBridgeOnce sync.Once
)

// pinGRPCServerCert is the bridge's TLS VerifyConnection: it accepts the local
// gRPC server only if the leaf cert it presents matches tlsFingerprint (the
// SHA-256 Start() recorded for that same cert). Used instead of CA/hostname
// verification, which don't apply to a self-signed loopback listener.
func pinGRPCServerCert(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("grpc-web bridge: gRPC server sent no certificate")
	}
	if tlsFingerprint == "" {
		return errors.New("grpc-web bridge: no pinned gRPC cert fingerprint (Start() not run?)")
	}
	sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
	if got := hex.EncodeToString(sum[:]); got != tlsFingerprint {
		return fmt.Errorf("grpc-web bridge: gRPC server cert %s does not match pinned %s", got, tlsFingerprint)
	}
	return nil
}

func initGRPCWebBridge() {
	grpcBridgeOnce.Do(func() {
		// HTTP/2 only: over TLS (https:// target) or cleartext h2c (http://),
		// chosen by serveGRPCWeb from grpcTargetPtr.
		var protos http.Protocols
		protos.SetHTTP2(true)
		protos.SetUnencryptedHTTP2(true)
		grpcH2Client = &http.Client{Transport: &http.Transport{
			Protocols: &protos,
			// Pin the leaf certificate (its SHA-256 is known in-process) instead of a
			// CA chain: a local process racing for the port can't impersonate the
			// server.
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec // leaf cert pinned in pinGRPCServerCert
				VerifyConnection:   pinGRPCServerCert,
			},
		}}
	})
}

// GRPCWebHandler returns an HTTP handler that proxies gRPC-web requests to the
// local gRPC server. It must be mounted after Start() has been called so that
// grpcTargetPtr is set.
func GRPCWebHandler() http.Handler {
	initGRPCWebBridge()
	return http.HandlerFunc(serveGRPCWeb)
}

// untrustedCallerHeader marks a bridged request whose caller the bridge cannot
// see: a reverse proxy on another host forwarded for it, and its
// X-Forwarded-For is not trusted (trustedForwarder is loopback-only). X-
// Forwarded-For then carries the proxy's own address, which reads as "home" to
// homeIP, and the only other thing remoteTrusted could judge — x-http-host —
// is the caller's own claim. Set by the bridge only, never taken from the
// request.
const untrustedCallerHeader = "X-Caller-Untrusted"

func serveGRPCWeb(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")

	// CORS preflight
	if r.Method == http.MethodOptions {
		setCORSHeaders(w)
		// Echo the requested headers (Allow-Origin:* without credentials is safe).
		if reqH := r.Header.Get("Access-Control-Request-Headers"); reqH != "" {
			w.Header().Set("Access-Control-Allow-Headers", reqH)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if !strings.HasPrefix(ct, "application/grpc-web") {
		http.NotFound(w, r)
		return
	}

	target := grpcTargetPtr.Load()
	if target == nil {
		http.Error(w, "gRPC server not ready", http.StatusServiceUnavailable)
		return
	}

	// Forward to the local gRPC server as a native gRPC/HTTP2 request. The
	// scheme must match how the server listens (TLS by default); the
	// bridge transport speaks HTTP/2 over either.
	scheme := "http://"
	if target.tls {
		scheme = "https://"
	}
	grpcURL := scheme + target.addr + r.URL.Path
	grpcReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, grpcURL, r.Body)
	if err != nil {
		log.Printf("[grpcweb] %s: %v", r.URL.Path, err)
		http.Error(w, "grpc-web bridge error", http.StatusInternalServerError)
		return
	}
	grpcReq.Header.Set("Content-Type", "application/grpc+proto")
	grpcReq.Header.Set("TE", "trailers")
	for k, vs := range r.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "grpc-timeout" || strings.HasPrefix(lk, "x-") {
			grpcReq.Header[k] = vs
		}
	}

	// The mark is the bridge's alone: a client must not be able to set it (the
	// x-* loop above forwarded whatever it sent) or to clear it.
	grpcReq.Header.Del(untrustedCallerHeader)

	// Tell the gRPC server the origin the browser used, so proxy URLs are
	// reachable from that browser with the right scheme. An explicit x-http-*
	// from the client wins; otherwise derive it from Host / X-Forwarded-*.
	if grpcReq.Header.Get("X-Http-Host") == "" {
		if h := r.Header.Get("X-Forwarded-Host"); h != "" {
			grpcReq.Header.Set("X-Http-Host", h)
		} else if r.Host != "" {
			grpcReq.Header.Set("X-Http-Host", r.Host)
		}
	}
	if grpcReq.Header.Get("X-Http-Scheme") == "" {
		switch {
		case r.Header.Get("X-Forwarded-Proto") != "":
			grpcReq.Header.Set("X-Http-Scheme", r.Header.Get("X-Forwarded-Proto"))
		case r.TLS != nil:
			grpcReq.Header.Set("X-Http-Scheme", "https")
		default:
			grpcReq.Header.Set("X-Http-Scheme", "http")
		}
	}
	// Pass the browser's address as X-Forwarded-For (overwriting any client
	// value) so per-IP rate limiting doesn't lump every web client into one
	// loopback bucket, and so remoteTrusted judges the browser's real address:
	// a reverse proxy in front of us appends it to X-Forwarded-For, whose
	// entries further left are the client's own.
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err != nil || host == "" {
		grpcReq.Header.Del("X-Forwarded-For")
	} else {
		if trustedForwarder(host) {
			if from, ok := forwardedClientIP(r.Header.Values("X-Forwarded-For")); ok {
				host = from
			}
		} else if len(r.Header.Values("X-Forwarded-For")) > 0 {
			// A proxy in front of us we don't trust: the address below is the
			// proxy's, the browser behind it is unknown. Mark it so remoteTrusted
			// fails closed instead of judging the proxy's network. A client that
			// reached us directly (Docker's bridge, a LAN device) sends no
			// X-Forwarded-For and keeps its verdict.
			grpcReq.Header.Set(untrustedCallerHeader, "1")
		}
		grpcReq.Header.Set("X-Forwarded-For", host)
	}

	resp, err := grpcH2Client.Do(grpcReq)
	if err != nil {
		if r.Context().Err() != nil {
			// The browser went away (a long poll such as PollRemote ends
			// this way every time a tab closes or reloads): not an error.
			return
		}
		log.Printf("[grpcweb] %s → upstream dial/RPC error (target %s): %v", r.URL.Path, grpcURL, err)
		http.Error(w, "grpc-web bridge: upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if gs := resp.Header.Get("Grpc-Status"); gs != "" && gs != "0" {
		log.Printf("[grpcweb] %s → grpc-status %s %q", r.URL.Path, gs, resp.Header.Get("Grpc-Message"))
	}

	setCORSHeaders(w)
	w.Header().Set("Content-Type", "application/grpc-web+proto")
	// gRPC-web requires 200 even when the RPC itself fails; status is in trailers.
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)

	// Stream frames through, flushing after each read so server-streaming RPCs
	// reach the browser live. gRPC and gRPC-web share the 5-byte frame format.
	buf := make([]byte, 16<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				if r.Context().Err() == nil {
					log.Printf("[grpcweb] write body: %v", werr)
				}
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if r.Context().Err() == nil {
				log.Printf("[grpcweb] read body: %v", rerr)
			}
			break
		}
	}

	// After the body is fully read, resp.Trailer is populated by the HTTP/2 client.
	// A trailers-only response (an RPC that fails before sending any message)
	// carries the status in the headers instead; the client still needs it in
	// the trailer frame.
	trailer := resp.Trailer
	if len(trailer) == 0 {
		trailer = http.Header{}
		for _, k := range []string{"Grpc-Status", "Grpc-Message", "Grpc-Status-Details-Bin"} {
			if vs := resp.Header.Values(k); len(vs) > 0 {
				trailer[k] = vs
			}
		}
	}
	if len(trailer) > 0 {
		var sb strings.Builder
		for k, vs := range trailer {
			for _, v := range vs {
				sb.WriteString(strings.ToLower(k))
				sb.WriteString(": ")
				sb.WriteString(v)
				sb.WriteString("\r\n")
			}
		}
		payload := []byte(sb.String())
		frame := make([]byte, 5+len(payload))
		frame[0] = 0x80 // trailer flag
		binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
		copy(frame[5:], payload)
		w.Write(frame) //nolint:errcheck
	}

	if canFlush {
		flusher.Flush()
	}
}

// See core.SetCORSHeaders for why the wildcard origin is safe here.
func setCORSHeaders(w http.ResponseWriter) {
	core.SetCORSHeaders(w,
		"POST, OPTIONS",
		"content-type, authorization, x-grpc-web, x-user-agent, x-profile-id, x-profile-session, x-http-host, x-http-scheme, grpc-timeout",
		"grpc-status, grpc-message, grpc-status-details-bin",
	)
}
