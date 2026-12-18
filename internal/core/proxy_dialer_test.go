package core

// Tests for ProxyDialer and its helpers. Everything runs on loopback:
// the proxies are minimal fakes (SOCKS5 per RFC 1928/1929, HTTP CONNECT
// per the raw protocol) served by listeners on 127.0.0.1, plus httptest
// for the direct-dial path. No external network, no DNS, no sleeps.

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// tunnelEcho writes a payload on conn and reads it back: the fake proxies
// echo whatever they receive, so a successful exchange proves the tunnel
// is up in both directions.
func tunnelEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	msg := []byte("hello tunnel")
	if _, err := conn.Write(msg); err != nil {
		t.Fatalf("tunnel write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("tunnel read: %v", err)
	}
	if string(buf) != string(msg) {
		t.Errorf("tunnel echo = %q, want %q", buf, msg)
	}
	conn.Close()
}

// deadAddr returns an address on loopback that is guaranteed closed: a
// listener is opened and immediately closed, so dialing it gets ECONNREFUSED.
func deadAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// fakeSOCKS5 is a minimal SOCKS5 proxy: greeting (optionally forcing
// username/password auth), CONNECT request parsing, and an echo tunnel.
type fakeSOCKS5Cfg struct {
	requireAuth bool
	user, pass  string
	replyCode   byte // SOCKS reply code sent after the request; 0 = success
}

type fakeSOCKS5 struct {
	addr string
	cfg  fakeSOCKS5Cfg

	accepted chan struct{}  // one token per accepted connection
	creds    chan [2]string // credentials received by the server
	targets  chan string    // CONNECT targets received by the server
}

func startFakeSOCKS5(t *testing.T, cfg fakeSOCKS5Cfg) *fakeSOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeSOCKS5{
		addr:     ln.Addr().String(),
		cfg:      cfg,
		accepted: make(chan struct{}, 16),
		creds:    make(chan [2]string, 16),
		targets:  make(chan string, 16),
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted <- struct{}{}
			go s.handle(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *fakeSOCKS5) handle(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))

	// Greeting: version, method count, methods.
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return
	}
	if hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	selected := byte(0xff)
	if s.cfg.requireAuth {
		for _, m := range methods {
			if m == 2 {
				selected = 2
				break
			}
		}
	} else {
		for _, m := range methods {
			if m == 0 {
				selected = 0
				break
			}
		}
		if selected == 0xff {
			for _, m := range methods {
				selected = m
				break
			}
		}
	}
	if _, err := c.Write([]byte{5, selected}); err != nil {
		return
	}
	if selected == 2 {
		// RFC 1929 subnegotiation: version 1, ulen, user, plen, pass.
		av := make([]byte, 2)
		if _, err := io.ReadFull(c, av); err != nil {
			return
		}
		if av[0] != 1 {
			return
		}
		user := make([]byte, av[1])
		if _, err := io.ReadFull(c, user); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(c, pl); err != nil {
			return
		}
		pass := make([]byte, pl[0])
		if _, err := io.ReadFull(c, pass); err != nil {
			return
		}
		s.creds <- [2]string{string(user), string(pass)}
		status := byte(0)
		if string(user) != s.cfg.user || string(pass) != s.cfg.pass {
			status = 1
		}
		if _, err := c.Write([]byte{1, status}); err != nil {
			return
		}
		if status != 0 {
			return
		}
	}

	// Request: version, cmd, reserved, ATYP, address, port.
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return
	}
	if req[0] != 5 || req[1] != 1 || req[2] != 0 {
		return
	}
	var host string
	switch req[3] {
	case 1: // IPv4
		ip := make([]byte, 4)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 3: // FQDN
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return
		}
		name := make([]byte, l[0])
		if _, err := io.ReadFull(c, name); err != nil {
			return
		}
		host = string(name)
	case 4: // IPv6
		ip := make([]byte, 16)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(c, port); err != nil {
		return
	}
	s.targets <- fmt.Sprintf("%s:%d", host, int(port[0])<<8|int(port[1]))

	// Reply: version, status, reserved, ATYP IPv4, BND.ADDR 0.0.0.0:0.
	if _, err := c.Write([]byte{5, s.cfg.replyCode, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	if s.cfg.replyCode != 0 {
		return
	}
	// Echo the tunnel payload.
	buf := make([]byte, 64*1024)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// fakeHTTPProxy is a minimal HTTP proxy: it reads the CONNECT request head,
// lets respond() write the status line, then echoes the tunneled bytes.
type httpProxyRespond func(c net.Conn, head string)

type fakeHTTPProxy struct {
	addr  string
	heads chan string // raw CONNECT request head, one per connection
}

func startFakeHTTPProxy(t *testing.T, respond httpProxyRespond) *fakeHTTPProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	p := &fakeHTTPProxy{addr: ln.Addr().String(), heads: make(chan string, 16)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(20 * time.Second))
				br := bufio.NewReader(c)
				var head strings.Builder
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					head.WriteString(line)
					if line == "\r\n" {
						break
					}
				}
				p.heads <- head.String()
				respond(c, head.String())
				// Echo the tunnel payload (br keeps any bytes buffered
				// past the request head).
				buf := make([]byte, 64*1024)
				for {
					n, err := br.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return p
}

func TestProxyDialerDirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "direct")
	}))
	defer srv.Close()

	dial := ProxyDialer("")
	client := &http.Client{Transport: &http.Transport{DialContext: dial}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf(`direct dial via ProxyDialer("") failed: %v`, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "direct" {
		t.Errorf("body = %q, want %q", body, "direct")
	}
}

// With MYCELIUM_DOCKER=1 the direct dialer gains a second resolver attempt:
// a reachable target still works, an unreachable one still fails. The
// resolver-splitting behaviour itself needs real DNS and is not testable here.
func TestProxyDialerDirectDockerEnv(t *testing.T) {
	t.Setenv("MYCELIUM_DOCKER", "1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	dial := ProxyDialer("")
	client := &http.Client{Transport: &http.Transport{DialContext: dial}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("direct dial with MYCELIUM_DOCKER=1 failed: %v", err)
	}
	resp.Body.Close()

	if _, err := dial(context.Background(), "tcp", deadAddr(t)); err == nil {
		t.Error("dial to a closed port should fail even with the Docker fallback")
	}
}

func TestProxyDialerSOCKS5Schemes(t *testing.T) {
	cases := []struct {
		name     string
		proxyURL string
		target   string
	}{
		{"no scheme defaults to socks5", "", "example.com:443"},
		{"socks5", "socks5://", "example.com:443"},
		{"socks5h", "socks5h://", "example.com:443"},
		{"public IP target", "socks5://", "93.184.216.34:443"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := startFakeSOCKS5(t, fakeSOCKS5Cfg{})
			proxyURL := tc.proxyURL + s.addr
			dial := ProxyDialer(proxyURL)
			conn, err := dial(context.Background(), "tcp", tc.target)
			if err != nil {
				t.Fatalf("dial through %s: %v", proxyURL, err)
			}
			tunnelEcho(t, conn)
			select {
			case got := <-s.targets:
				if got != tc.target {
					t.Errorf("proxy saw target %q, want %q", got, tc.target)
				}
			default:
				t.Error("proxy received no CONNECT target")
			}
		})
	}
}

// In Docker the proxied dialer resolves the proxy host through the
// container engine's DNS; with an IP-literal proxy that path is exercised
// without any DNS lookup.
func TestProxyDialerProxiedDockerEnv(t *testing.T) {
	t.Setenv("MYCELIUM_DOCKER", "1")
	s := startFakeSOCKS5(t, fakeSOCKS5Cfg{})
	dial := ProxyDialer("socks5://" + s.addr)
	conn, err := dial(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("dial with MYCELIUM_DOCKER=1: %v", err)
	}
	tunnelEcho(t, conn)
}

func TestProxyDialerSOCKS5Auth(t *testing.T) {
	t.Run("schemeless with credentials", func(t *testing.T) {
		s := startFakeSOCKS5(t, fakeSOCKS5Cfg{requireAuth: true, user: "alice", pass: "s3cr3t"})
		dial := ProxyDialer("alice:s3cr3t@" + s.addr)
		conn, err := dial(context.Background(), "tcp", "example.com:443")
		if err != nil {
			t.Fatalf("dial with credentials: %v", err)
		}
		tunnelEcho(t, conn)
		select {
		case creds := <-s.creds:
			if creds != [2]string{"alice", "s3cr3t"} {
				t.Errorf("proxy got credentials %v, want [alice s3cr3t]", creds)
			}
		default:
			t.Error("proxy received no credentials")
		}
	})

	t.Run("wrong credentials", func(t *testing.T) {
		s := startFakeSOCKS5(t, fakeSOCKS5Cfg{requireAuth: true, user: "alice", pass: "s3cr3t"})
		dial := ProxyDialer("socks5://bob:wrong@" + s.addr)
		_, err := dial(context.Background(), "tcp", "example.com:443")
		if err == nil || !strings.Contains(err.Error(), "authentication failed") {
			t.Errorf("want auth failure, got %v", err)
		}
	})

	t.Run("server requires auth, client offers none", func(t *testing.T) {
		s := startFakeSOCKS5(t, fakeSOCKS5Cfg{requireAuth: true})
		dial := ProxyDialer("socks5://" + s.addr)
		_, err := dial(context.Background(), "tcp", "example.com:443")
		if err == nil || !strings.Contains(err.Error(), "no acceptable authentication methods") {
			t.Errorf("want handshake failure, got %v", err)
		}
	})
}

func TestProxyDialerSOCKS5ServerRefuses(t *testing.T) {
	s := startFakeSOCKS5(t, fakeSOCKS5Cfg{replyCode: 0x05})
	dial := ProxyDialer("socks5://" + s.addr)
	_, err := dial(context.Background(), "tcp", "example.com:443")
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("want socks reply 0x05 error, got %v", err)
	}
}

func TestProxyDialerProxyUnreachable(t *testing.T) {
	dead := deadAddr(t)
	for _, scheme := range []string{"socks5://", "http://"} {
		dial := ProxyDialer(scheme + dead)
		if _, err := dial(context.Background(), "tcp", "example.com:443"); err == nil {
			t.Errorf("%s: dial to unreachable proxy should fail", scheme)
		}
	}
}

func TestProxyDialerHTTPConnect(t *testing.T) {
	ok := func(c net.Conn, head string) {
		c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	}

	t.Run("tunnel established", func(t *testing.T) {
		p := startFakeHTTPProxy(t, ok)
		dial := ProxyDialer("http://" + p.addr)
		conn, err := dial(context.Background(), "tcp", "example.com:443")
		if err != nil {
			t.Fatalf("CONNECT dial: %v", err)
		}
		tunnelEcho(t, conn)
		head := <-p.heads
		if !strings.Contains(head, "CONNECT example.com:443 HTTP/1.1") {
			t.Errorf("request head = %q, want CONNECT example.com:443", head)
		}
		if !strings.Contains(head, "Host: example.com:443") {
			t.Errorf("request head = %q, want Host: example.com:443", head)
		}
	})

	t.Run("proxy authorization", func(t *testing.T) {
		p := startFakeHTTPProxy(t, ok)
		dial := ProxyDialer("http://user:pass@" + p.addr)
		conn, err := dial(context.Background(), "tcp", "example.com:443")
		if err != nil {
			t.Fatalf("CONNECT dial with credentials: %v", err)
		}
		tunnelEcho(t, conn)
		head := <-p.heads
		cred := base64.StdEncoding.EncodeToString([]byte("user:pass"))
		if !strings.Contains(head, "Proxy-Authorization: Basic "+cred) {
			t.Errorf("request head = %q, want Basic %s", head, cred)
		}
	})

	t.Run("non-200 status", func(t *testing.T) {
		p := startFakeHTTPProxy(t, func(c net.Conn, head string) {
			c.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"))
		})
		dial := ProxyDialer("http://" + p.addr)
		_, err := dial(context.Background(), "tcp", "example.com:443")
		if err == nil ||
			!strings.Contains(err.Error(), "proxy CONNECT example.com:443") ||
			!strings.Contains(err.Error(), "407") {
			t.Errorf("want CONNECT 407 error, got %v", err)
		}
	})

	t.Run("malformed response", func(t *testing.T) {
		p := startFakeHTTPProxy(t, func(c net.Conn, head string) {
			c.Write([]byte("not an HTTP response\r\n\r\n"))
		})
		dial := ProxyDialer("http://" + p.addr)
		if _, err := dial(context.Background(), "tcp", "example.com:443"); err == nil {
			t.Error("want error for malformed CONNECT response")
		}
	})
}

// A cancelled context must unblock the CONNECT exchange promptly.
func TestProxyDialerHTTPConnectContextCancel(t *testing.T) {
	release := make(chan struct{})
	p := startFakeHTTPProxy(t, func(c net.Conn, head string) {
		<-release // stall the exchange until the test cancels
	})
	dial := ProxyDialer("http://" + p.addr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := dial(ctx, "tcp", "example.com:443")
		done <- err
	}()

	// Wait until the proxy has the request, so the cancellation lands
	// mid-exchange rather than before the dial.
	select {
	case <-p.heads:
	case <-time.After(10 * time.Second):
		t.Fatal("proxy never received the CONNECT request")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("dial succeeded despite context cancellation")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dial did not return after context cancellation")
	}
	close(release)
}

func TestProxyDialerUnsupportedScheme(t *testing.T) {
	for _, proxyURL := range []string{"ftp://127.0.0.1:21", "gopher://127.0.0.1:70"} {
		dial := ProxyDialer(proxyURL)
		_, err := dial(context.Background(), "tcp", "example.com:443")
		if err == nil || !strings.Contains(err.Error(), "unsupported proxy scheme") {
			t.Errorf("%s: want unsupported-scheme error, got %v", proxyURL, err)
		}
	}
}

func TestProxyDialerInvalidURL(t *testing.T) {
	for _, proxyURL := range []string{"http://exa mple:80", "socks5://[::1", "http://host:port\x00"} {
		dial := ProxyDialer(proxyURL)
		_, err := dial(context.Background(), "tcp", "example.com:443")
		if err == nil || !strings.Contains(err.Error(), "invalid proxy url") {
			t.Errorf("%q: want invalid-URL error, got %v", proxyURL, err)
		}
	}
}

// guardProxiedTarget must refuse non-public targets before the proxy is
// ever dialed, even with a proxy configured.
func TestProxyDialerRefusesNonPublicTargets(t *testing.T) {
	s := startFakeSOCKS5(t, fakeSOCKS5Cfg{})
	dial := ProxyDialer("socks5://" + s.addr)

	blocked := []string{
		"127.0.0.1:443",
		"[::1]:443",
		"0.0.0.0:80",
		"169.254.169.254:80",
		"[fe80::1]:443",
		"224.0.0.1:80",
		"10.0.0.1:443",
		"192.168.1.1:443",
		"172.16.0.1:443",
		"[fd00::1]:443",
		"100.64.0.1:443", // CGNAT
		"localhost:80",
		"mycontainer:8080",
		"app.local:80",
		"db.internal:5432",
		"printer.lan:80",
		"router.home.arpa:80",
		"nas.localdomain:80",
		"web.localhost:80",
		"0x7f.1:80",
		"017.0.0.1:80",
		"2130706433:80",
		"127.0.0.1", // no port: the bare host is still vetted
	}
	for _, addr := range blocked {
		_, err := dial(context.Background(), "tcp", addr)
		if err == nil {
			t.Errorf("dial(%s) succeeded, want refused", addr)
		} else if !strings.Contains(err.Error(), "refusing") {
			t.Errorf("dial(%s) error = %v, want refusal", addr, err)
		}
		select {
		case <-s.accepted:
			t.Errorf("blocked target %s still reached the proxy", addr)
		default:
		}
	}
}

func TestNumericHostLike(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"2130706433", true},
		{"0x7f.1", true},
		{"0X7F.1", true},
		{"017.0.0.1", true},
		{"1.2.3", true},
		{"1.2.3.4", true},
		{"example.com", false},
		{"1.2.3.4.5", false},
		{"0x1.2.3.4.5", false},
		{"0x", false},
		{"0xzz", false},
		{"", false},
		{"a.b", false},
	}
	for _, tc := range cases {
		if got := NumericHostLike(tc.host); got != tc.want {
			t.Errorf("NumericHostLike(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestCheckEgressURL(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		rawURL  string
		proxied bool
		wantErr bool
	}{
		{"proxied public URL", "https://example.com/stream", true, false},
		{"proxied loopback", "https://127.0.0.1/", true, true},
		{"proxied private", "http://192.168.1.50/admin", true, true},
		{"proxied single label", "http://mycontainer/", true, true},
		{"proxied bad URL", "://broken", true, true},
		{"proxied hostless", "not-a-url", true, true},
		{"direct loopback", "http://127.0.0.1:8080/", false, true},
		{"direct numeric trick", "http://0x7f.1/", false, true},
		{"direct public IP", "http://93.184.216.34/", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckEgressURL(ctx, tc.rawURL, tc.proxied)
			if tc.wantErr && err == nil {
				t.Errorf("CheckEgressURL(%q, proxied=%v) = nil, want error", tc.rawURL, tc.proxied)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("CheckEgressURL(%q, proxied=%v) = %v, want nil", tc.rawURL, tc.proxied, err)
			}
		})
	}
}
