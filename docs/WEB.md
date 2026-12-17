# Serving the Pileus web app (PWA)

mycelium exposes everything the Pileus Flutter **web** build needs over plain
HTTP/1.1, so it works from a browser with no native-gRPC support. This doc covers
what the browser talks to and what an operator must configure for it to actually
play video.

## What the browser uses

| Surface | Path | Notes |
|---|---|---|
| gRPC-web bridge | `POST /grpc/<pkg.Service>/<Method>` | Hand-rolled bridge in `internal/pileus/grpcweb.go` — no external deps. Also answered at the bare method path (`POST /mycelium.AuthService/Login`) for grpc-web clients that drop the `/grpc` segment when resolving the method URL. |
| HLS proxy | `GET /proxy/playlist.m3u8?…` / `GET /proxy/segment.ts?…` | Not auth-gated. All auth/context is **in the query string** (`data`, `origin`, `cookies`, `xhdr`, `sid`, `uid`, `vpn`/`egr`) so a bare `<video src>` works — no custom request headers. Responses carry `Access-Control-Allow-Origin: *`. |
| Image proxy | `GET /img?u=<b64 url>[&w=<px>]` | Re-encodes to WebP, disk-cached, fail-open (302 to origin). `w` scales down to a width rounded up to 160/240/360/480/720/960/1280 (wider = full size). |

The gRPC-web bridge:

- speaks h2c **or** h2+TLS to the in-process gRPC server depending on whether
  that listener has TLS (`pileus_grpc_tls`, on by default) — the loopback hop
  skips cert verification (the native client pins by fingerprint, not CA);
- **flushes every frame** as it arrives, so server-streaming RPCs
  (`MediaPipeline.ResolveStream` and its `{progress}` pre-buffer narration) reach
  the browser incrementally instead of all at once when the RPC ends;
- CORS: `Allow-Origin: *`, and the preflight echoes back whatever the browser
  puts in `Access-Control-Request-Headers` (plus a static allow-list that
  includes `x-http-host` / `x-http-scheme`).

## The resolver and playable URLs

`MediaPipeline.ResolveStream` never hands the player an upstream URL (except
`direct_stream` plugins, e.g. a LAN media server). It returns a `/proxy/...` URL built as
`<scheme>://<host>/proxy/...`. Two things decide `<scheme>://<host>`:

1. **Host** — precedence, strongest first:
   1. `x-http-host` from client metadata: the address the client reached the
      server at (Pileus sends it on every call; on the web path the bridge
      **synthesises** it from `X-Forwarded-Host` or `Host`). Accepts a full
      origin, `host:port`, or a bare host — a bare host is a browser on the
      default port of its scheme (443/80). Loopback is ignored. It is what
      certainly works for that client, so nothing overrides it;
   2. a client on the tailnet that sent no address: the tailnet address it
      dialed ([remote-access.md](remote-access.md));
   3. `server_host` setting / `MYCELIUM_SERVER_HOST` env — only for clients
      that send no address (older or third-party ones), may include a scheme
      (`https://media.example.com`);
   4. `peer.LocalAddr` of the native gRPC connection (right with host
      networking; a container address behind Docker's bridge);
   5. `127.0.0.1:<port>` (player on the same machine).
2. **Scheme** — the one of the winning address: `x-http-scheme` metadata
   (bridge sets it from `X-Forwarded-Proto`, else `https` if mycelium itself
   terminates TLS, else `http`) or the scheme of a full-origin `x-http-host`;
   `server_host`'s own scheme only when it is the one used. An `https` page
   therefore never gets `http` media URLs.

**Why it matters:** a PWA served over `https://` cannot load `http://` media
(mixed content). The proxy URL must come back `https://…` and resolve to a host
the browser can reach.

## Operator checklist for the web path

Using *Access from outside home* (Tailscale, [remote-access.md](remote-access.md))?
None of the steps below apply to the tailnet address: it has its own trusted
certificate and the proxy URLs follow it. Install the
iPhone PWA from `https://<name>.<tailnet>.ts.net/app/` only.

- [ ] Terminate **TLS** in front of `/grpc`, `/proxy` and `/img` (reverse proxy
      or mycelium's own TLS), and have the reverse proxy send
      `X-Forwarded-Proto: https` and `X-Forwarded-Host`.
- [ ] The reverse proxy must pass `Host` (or `X-Forwarded-Host`) through: the
      proxy URLs follow the origin the page was loaded from.
- [ ] `network_mode: host` (or `go run` in development): `x-http-host` / `peer.LocalAddr` are
      enough; still needs TLS in front for an `https` PWA.
- [ ] Bridge / Docker-published ports: Pileus sends the address and port it
      reached the server at, which is the published one. `MYCELIUM_SERVER_HOST`
      is only needed for clients that send no address.
- [ ] `X-Forwarded-For` (used for per-IP rate limiting on `/admin/login`,
      `/proxy` and `/img`) is only trusted from a connection arriving via
      loopback by default. If your reverse proxy runs on a dedicated LAN IP
      instead of loopback, set `MYCELIUM_TRUSTED_PROXY_CIDRS` (comma-separated
      CIDRs, e.g. `MYCELIUM_TRUSTED_PROXY_CIDRS=10.0.0.5/32`) to that proxy's
      IP — otherwise its `X-Forwarded-For` is ignored and rate limiting keys
      on the proxy's own IP for every client behind it.
- [ ] HLS in Chrome/Firefox needs `hls.js` on the Dart side (Safari plays HLS
      natively). mycelium does not transmux.

## Known gaps

- The web app is served under `/app/`; `/` returns a JSON status blob. The Dart
  client uses an absolute `<origin>/grpc/` channel, so `/app/` is fine — moving
  the bundle to `/` would collide with existing root paths (`/health`,
  `/assets`, `/manifest.json`, …).
- `/proxy/*` URLs are HMAC-signed (`data`, `origin`, `cookies`, `xhdr`, `vpn`,
  `egr`, `sid`, `uid`, and `xsub` — external subtitles — when present) — see `internal/core/proxy_sign.go` — so they can't be forged.
  `/proxy/*` and `/img` both dial upstreams through the SSRF-guarded dialer
  (`internal/core/ssrf.go`).
