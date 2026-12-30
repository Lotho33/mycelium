package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"mycelium/internal/api"
	"mycelium/internal/backup"
	"mycelium/internal/core"
	"mycelium/internal/downloads"
	"mycelium/internal/engine"
	"mycelium/internal/logometa"
	"mycelium/internal/managers"
	"mycelium/internal/pileus"
	"mycelium/internal/remote"
)

// defaultMemLimitBytes is the soft heap cap used when GOMEMLIMIT is unset,
// sized for low-RAM hosts.
const defaultMemLimitBytes = 350 << 20 // 350 MiB

// applyMemoryLimit sets a soft heap limit (the GC collects more eagerly near
// it; it never refuses an allocation). An operator-set GOMEMLIMIT wins.
func applyMemoryLimit() {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	debug.SetMemoryLimit(defaultMemLimitBytes)
}

// newCFResolver builds the resolver init() installs: every lookup goes to the
// given servers over IPv4. servers is kept a parameter so a test can point the
// very same Dial at local listeners instead of the public resolvers.
func newCFResolver(servers []string) *net.Resolver {
	var dnsNext atomic.Uint32
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			server := servers[int(dnsNext.Add(1)-1)%len(servers)]
			// Honour network: an answer that doesn't fit in the UDP datagram
			// (TC=1) is retried by the resolver over TCP, and a Dial that
			// always returned a UDP socket would hand back that truncated
			// answer as if it were complete.
			if network != "udp" {
				network = "tcp4"
			} else {
				network = "udp4"
			}
			return d.DialContext(ctx, network, server)
		},
	}
}

// init makes every DNS lookup of the process go to public resolvers over IPv4
// (net.DefaultResolver and http.DefaultTransport), bypassing a possibly broken
// local resolver.
func init() {
	// Alternate the server per dial: the Go resolver dials again on each retry,
	// so a filtered server doesn't break every lookup.
	cfResolver := newCFResolver([]string{"1.1.1.1:53", "8.8.8.8:53"})
	net.DefaultResolver = cfResolver

	cfDialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Resolver:  cfResolver,
	}
	http.DefaultTransport = &http.Transport{
		DialContext: cfDialer.DialContext,
		// Non-nil: code that clones DefaultTransport and edits its TLS
		// config (tailscale's control client) would dereference nil. An
		// empty config is Go's default; HTTP/2 stays off as before (custom
		// DialContext, no ForceAttemptHTTP2).
		TLSClientConfig:       &tls.Config{},
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// corsMiddleware sets the CORS headers for API clients (see
// core.SetCORSHeaders for why the wildcard origin is safe).
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The gRPC-web bridge sets its own CORS headers and answers its own
		// preflight, on /grpc/ and on the bare /mycelium.<Service>/ paths.
		if strings.HasPrefix(r.URL.Path, "/grpc/") || strings.HasPrefix(r.URL.Path, "/mycelium.") {
			next.ServeHTTP(w, r)
			return
		}

		core.SetCORSHeaders(w, "GET, POST, PUT, DELETE, OPTIONS", "Content-Type, X-Auth-Token", "")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// securityHeadersMiddleware sets baseline browser hardening. The dashboard,
// the web app (/app) and the unauthenticated media endpoints share one
// origin: no MIME sniffing, no framing, no Referer leak of signed URLs, and
// a sandbox CSP on endpoints that relay third-party bytes.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "same-origin")
		p := r.URL.Path
		if p == "/img" || p == "/img/versus" || p == "/plugin-icon" || strings.HasPrefix(p, "/plugin-icon/") || strings.HasPrefix(p, "/profile-avatar/") || strings.HasPrefix(p, "/proxy/") {
			h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
		}
		next.ServeHTTP(w, r)
	})
}

// maxRequestBody is the largest request body accepted on path p: a few KB
// of JSON everywhere except plugin upload, the plugin file editor and the
// gRPC-web bridge.
func maxRequestBody(p string) int64 {
	switch {
	case p == "/admin/lua-plugins/upload":
		return 64 << 20
	case p == "/admin/backup/inspect", p == "/setup/restore/inspect":
		return api.MaxBackupUpload
	case p == "/admin/playlist-imports":
		return api.ImportMaxUpload
	case strings.HasPrefix(p, "/admin/pileus/profiles/") && strings.HasSuffix(p, "/avatar"):
		return 11 << 20
	case strings.HasPrefix(p, "/admin/lua-plugins/file/"):
		return 4 << 20
	case strings.HasPrefix(p, "/grpc/") || strings.HasPrefix(p, "/mycelium."):
		return 8 << 20 // gRPC's own default max message is 4 MiB
	}
	return 1 << 20
}

func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody(r.URL.Path))
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	restrictUmask()
	applyMemoryLimit()
	log.SetOutput(api.UILogs)

	// Daily log file data/logs/<date>.log (reopened on the first write after
	// midnight).
	logDir := core.AppPath("data", "logs")
	if err := os.MkdirAll(logDir, 0755); err == nil {
		api.UILogs.SetFileOutput(newDailyLogFile(logDir))
	}

	log.Println("[server] avvio...")

	managers.Settings.Load()
	if err := managers.Settings.LoadError(); err != nil {
		log.Fatalf("[server] %v", err)
	}
	if err := managers.InitDB(); err != nil {
		log.Fatalf("[server] DB init failed: %v", err)
	}
	// A restore scheduled from the dashboard is applied now, before anything
	// reads the settings, keys, VPN exits or plugins it may replace.
	backup.ApplyPending()

	// The dashboard setting wins over MYCELIUM_EGRESS_IPV6 once saved.
	if v := managers.Settings.GetString("egress_ipv6", ""); v != "" {
		core.SetEgressPreferIPv6(core.ParseBoolish(v))
	}

	// An explicit REDIS_ADDR means the deployment ships a Redis (the compose
	// files do): give it time to come up instead of giving up on the first
	// ping. Without Redis the process runs degraded for its whole life —
	// task outcomes and plugin status are never recorded, so every plugin
	// with scheduled tasks shows "syncing" forever in Pileus.
	redisAddr := os.Getenv("REDIS_ADDR")
	redisExpected := redisAddr != ""
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	redisWait := 5 * time.Second
	if redisExpected {
		redisWait = 90 * time.Second
	}
	if err := managers.InitRedisWait(redisAddr, redisWait); err != nil {
		log.Printf("[server] Redis unavailable (%s): %v — running without cache", redisAddr, err)
		if redisExpected && os.Getenv("MYCELIUM_DOCKER") == "1" {
			core.SafeGo("redis/late-restart", func() { restartWhenRedisAppears(redisAddr) })
		}
	}

	core.SetupHTTPClient()

	// Optional browser service: an external process implementing a small HTTP
	// API (/v1/navigate, /v1/eval, /v1/sniff, /v1/fetch, /health — see
	// internal/managers/browser_client.go) used by mycelium.browser.* and, for
	// upstream fetches, by the HLS proxy. Not configured: those SDK calls fail
	// closed and upstream fetches go out directly.
	// Address and key: dashboard setting first, else MYCELIUM_BROWSER_URL /
	// MYCELIUM_BROWSER_API_KEY.
	managers.ApplyBrowserServiceConfig()

	if strings.TrimSpace(os.Getenv("MYCELIUM_STATIC_PAIRING_CODE")) != "" {
		if pileus.StaticPairingCode() == "" {
			log.Printf("[server] MYCELIUM_STATIC_PAIRING_CODE ignorato: servono almeno 10 caratteri")
		} else {
			log.Printf("[server] codice di abbinamento statico attivo: qualunque dispositivo che lo conosce può abbinarsi")
		}
	}

	// Plugin egress proxy: VPN_PROXY_URL (full URL, e.g. socks5://host:1080),
	// WARP_SOCKS5_ADDR (bare host:port), else the value last saved from the
	// dashboard.
	vpnProxy := os.Getenv("VPN_PROXY_URL")
	if vpnProxy == "" {
		vpnProxy = os.Getenv("WARP_SOCKS5_ADDR")
	}
	if vpnProxy == "" {
		vpnProxy = managers.Settings.GetString("vpn_proxy_url", "")
	}
	if vpnProxy != "" {
		engine.LuaPlugins.SetProxyAddr(vpnProxy)
	}
	// Seed the "warp" egress profile from that proxy; plugins pick exits by name.
	managers.InitEgressDefaults(vpnProxy)
	// Restart the wireproxy subprocesses of the saved WireGuard profiles (they
	// die with the process). In the background: not needed to serve.
	core.SafeGo("managers/reapply-wireproxy-boot", managers.ReapplyWireproxyAtBoot)
	// Before anything can ask for a logo (plugins, then the gRPC server).
	logometa.Busy = func() bool {
		return managers.Sessions.ActiveWithin(30*time.Second) || api.ConvertingImages()
	}
	if err := engine.LuaPlugins.LoadAll(core.AppPath("plugins")); err != nil {
		log.Printf("[server] lua plugin scan error: %v", err)
	}
	// Search filters ready before the first client asks (see GetSearchFilters).
	pileus.WarmAllSearchFilters()
	pileus.LoadPlaylistImports()
	// Master secret for the device JWTs, the proxy-URL signature and the admin
	// session cookie.
	jwtSecret := loadOrCreateJWTSecret()
	// Signs every /proxy/* URL mycelium mints, so the proxy isn't an open relay.
	core.SetProxySignKey(jwtSecret)
	// Signs the admin session cookie (self-verifying: survives restarts).
	api.SetAdminSessionKey(jwtSecret)
	// Device JWT key: derived, like the two keys above.
	pileusJWTKey := pileus.DeriveJWTSecret(jwtSecret)
	grpcAddr := managers.Settings.GRPCPort()
	// gRPC TLS is on by default: clients pin the certificate fingerprint
	// published by /pileus/info. pileus_grpc_tls=false serves plaintext.
	var tlsCert *tls.Certificate
	if managers.Settings.GetBool("pileus_grpc_tls", true) {
		cert, err := pileus.GenerateOrLoadTLSCert(managers.Settings.GetString, managers.Settings.SaveInternal)
		if err != nil {
			log.Printf("[server] generazione certificato TLS gRPC fallita, si prosegue in chiaro: %v", err)
		} else {
			tlsCert = &cert
		}
	}
	pileusSrv := pileus.Start(":"+grpcAddr, pileusJWTKey, tlsCert)

	// Offline downloads: best-effort, a failure only disables them.
	downloads.SetSignKey(jwtSecret)
	if dm, err := downloads.Init(core.AppPath("data", "downloads"), pileus.DownloadResolver); err != nil {
		log.Printf("[server] download offline disattivati: %v", err)
	} else {
		downloads.M = dm
		dm.Start(context.Background())
		if !dm.FFmpegAvailable() {
			log.Printf("[server] ffmpeg non trovato: i download offline di film ed episodi restano disattivati")
		}
	}

	if !managers.Settings.IsSetupDone() {
		log.Printf("🛑 [Primo Avvio] Configurazione mancante: apri http://<indirizzo-del-server>:%s/setup per iniziare.", managers.Settings.ServerPort())
	}

	// LAN discovery responder (internal/api/discovery.go).
	api.StartDiscovery()

	mux := http.NewServeMux()

	fs := http.FileServer(http.Dir(core.AppPath("web", "static")))
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Files only: no directory listings.
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		fs.ServeHTTP(w, r)
	})))

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		// Unauthenticated: no plugin list here.
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"online"}`))
	})

	api.SetupRoutes(mux)
	api.InternalRoutes(mux)
	api.AdminRoutes(mux)

	// gRPC-web endpoint for the web app: /grpc/<pkg.Service>/<Method>.
	grpcWeb := pileus.GRPCWebHandler()
	mux.Handle("POST /grpc/", http.StripPrefix("/grpc", grpcWeb))
	mux.Handle("OPTIONS /grpc/", http.StripPrefix("/grpc", grpcWeb))
	// Prefix-less fallback: package:grpc web clients resolve the absolute
	// method path against the channel URI, dropping "/grpc". Mount the bridge
	// on each service's subtree (keep in sync with pileus.Start).
	for _, svc := range []string{
		"/mycelium.AuthService/",
		"/mycelium.MediaPipeline/",
		"/mycelium.PluginService/",
	} {
		mux.Handle("POST "+svc, grpcWeb)
		mux.Handle("OPTIONS "+svc, grpcWeb)
	}

	port := managers.Settings.ServerPort()
	handler := securityHeadersMiddleware(corsMiddleware(api.SameOriginMiddleware(bodyLimitMiddleware(mux))))
	// newHTTPServer is shared with the tailnet listeners (internal/remote), so
	// both serve the same handler with the same limits.
	newHTTPServer := func(h http.Handler) *http.Server {
		return &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
	}
	srv := newHTTPServer(handler)
	srv.Addr = ":" + port

	lis, err := net.Listen("tcp", ":"+port)
	if err != nil {
		log.Fatalf("[server] listen :%s: %v", port, err)
	}
	log.Printf("[server] listening on :%s", port)

	serveStopped := make(chan struct{})
	go serveLan(srv, lis, serveStopped)

	// Access from outside home (off by default): joins the tailnet in the
	// background, after the LAN is served, so a slow control server never
	// delays it.
	api.InitRemoteAccess(remote.Config{
		Handler:   handler,
		NewServer: newHTTPServer,
		GRPC:      pileusSrv,
		HTTPPort:  port,
		GRPCPort:  grpcAddr,
	})

	log.Println("🏁 Mycelium pronto.")

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-quit:
	case <-serveStopped:
	}

	log.Println("[server] shutting down...")

	stopServing(srv, pileusSrv, api.CloseEventStreams, api.StopRemoteAccess)
	engine.LuaPlugins.Shutdown()
	managers.Redis.Close()

	log.Println("[server] shutdown complete.")
}

// serveLan serves the LAN and reports on stopped when the server stops for a
// reason other than Shutdown. Any other error — a permanent Accept failure,
// the listener closed under Serve — means the port is dead for good and the
// process still has to go through the shutdown below, so it must not exit
// here: that would skip stopServing, the plugins and Redis.
func serveLan(srv *http.Server, lis net.Listener, stopped chan<- struct{}) {
	if err := srv.Serve(lis); err != nil && err != http.ErrServerClosed {
		log.Printf("[server] serve stopped: %v", err)
		close(stopped)
	}
}

// loadOrCreateJWTSecret returns the 32-byte master secret stored in
// settings, generating it on first boot.
func loadOrCreateJWTSecret() []byte {
	const key = "pileus_jwt_secret"
	stored := managers.Settings.GetString(key, "")
	if stored != "" {
		b, err := hex.DecodeString(stored)
		if err == nil && len(b) == 32 {
			return b
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("[server] jwt secret gen: %v", err)
	}
	// Unsaved, every restart would mint a new secret and void every session,
	// device token and signed URL.
	if err := managers.Settings.SaveInternal(map[string]any{key: hex.EncodeToString(b)}); err != nil {
		log.Fatalf("[server] jwt secret save: %v", err)
	}
	return b
}

// restartWhenRedisAppears covers a Redis that comes up after InitRedisWait
// gave up: managers.Redis is set once at boot and read without locks, so it
// can't be swapped in later. Once Redis answers, the process exits cleanly
// (SIGTERM, same as Network → "Riavvia" in the dashboard) and the container
// restart policy starts it again, this time with Redis.
func restartWhenRedisAppears(addr string) {
	for {
		time.Sleep(15 * time.Second)
		if managers.RedisReachable(addr) {
			log.Printf("[server] Redis (%s) ora raggiungibile: riavvio per collegarlo", addr)
			if proc, err := os.FindProcess(os.Getpid()); err == nil {
				_ = proc.Signal(syscall.SIGTERM)
			}
			return
		}
	}
}
