# Pileus client contract

Cross-repo contract notes between mycelium (this repo) and the Pileus client.
Covers wire behaviour that isn't captured by the `.proto` files alone. Extend
it as other contracts need pinning down.

---

## ResolveStream — progress contract

`MediaPipeline.ResolveStream` (`third_party/stipes-sdk/proto/media.proto`, served by
`internal/pileus/media_handler.go`) is server-streaming:

```
zero or more  ResolveStreamEvent{ progress: ResolveProgress }
exactly one   ResolveStreamEvent{ result:   ResolveResponse }   ← ends the stream
```

…or the RPC returns a gRPC error instead of a `{result}` on outright failure.

### `ResolveProgress` today (unchanged)

```proto
message ResolveProgress {
  string message = 1;   // free text, shown verbatim under the spinner
  string status  = 2;   // "loading" | "success" | "error" | "warning"
}
```

Client rules the server relies on (do not change without a coordinated bump):

| `status`   | client rendering                    |
|------------|-------------------------------------|
| `loading`  | text only (spinner keeps spinning)  |
| `success`  | ✓ green                             |
| `error`    | ✗ red — **informational, does NOT end the RPC** |
| `warning`  | ! amber                             |
| anything else | treated as `loading`             |

- Only the **latest** progress event is shown.
- 30 s client inactivity timeout, reset on every event. The server must keep
  events flowing at least every few seconds during any long phase.
- **Keep-alive (server):** whenever the stream has been silent for 10 s
  (`resolveKeepAliveEvery`, `internal/pileus/resolve_sender.go`) the server
  re-sends the **last** progress event (same `message`/`status`; "Ricerca
  della sorgente…" if the plugin hasn't said anything yet). Clients must
  treat a repeated message as a no-op, not as a new phase.

### Phases the server narrates

1. **Plugin resolve** (`b.ResolveStream(...)`): embed page load, stream
   extraction, upstream URL/token construction. Lua plugins narrate this
   themselves via `mycelium.progress(status, message)` — arbitrary
   plugin-authored text, `status` one of the 4 values above.

2. **HLS head pre-buffer**: before `{result}`, for HLS
   streams that go through mycelium's proxy (i.e. **not** `direct_stream`
   plugins), the server fetches the media playlist + the first few media
   segments itself, warming its proxy cache, and emits:

   | `message`                              | `status`  | when |
   |----------------------------------------|-----------|------|
   | `Preparazione flusso…`                 | `loading` | fetching the master/variant playlist |
   | `Preparazione flusso… N/M segmenti`    | `loading` | after each pre-buffered segment |
   | `Preparazione flusso… (attesa CDN)`    | `loading` | heartbeat while one segment is slow (count didn't advance) |

   Then `{result}`. Net effect: `{result}` arrives a little later (pre-buffer
   target met, or `prebuffer_max_wait_ms` elapsed), but the segments it points
   at are already warm in RAM, so playback starts almost immediately, and the
   buffering wait has a readable `N/M` readout.

   `status` is always `loading`; a client that only reads `message` just
   shows the text.

### Where the "press play → picture" time goes

- `resolved_url` returned in `{result}` points at **mycelium's own HTTP proxy**
  (`http://<host>/proxy/playlist.m3u8?…` for HLS, `…/proxy/segment.ts?…` for
  progressive) for every plugin **except** those with `direct_stream: true`
  (e.g. a LAN media server), which get a raw upstream URL. So for every proxied stream
  (VOD and live alike) mycelium proxies every byte and has full visibility
  into the buffering phase.
- mycelium does **not** transcode/remux — `ProxySegment` is a byte pipe
  (`io.Copy`), with only a cheap MPEG-TS-sync fix for image-wrapped segments.
- Inside `ResolveStream` (before `{result}`): the plugin resolve, narrated by
  the plugin itself.
- After `{result}`: the player opens `resolved_url`,
  mycelium fetches + rewrites the m3u8, then the player pulls the first several
  segments through `/proxy/segment.ts` — one upstream GET each. On weak boxes +
  slow CDN this is the tens-of-seconds wait. The pre-buffer step moves the
  first N of those fetches *before* `{result}` so they can be measured and
  reported, and serves them warm afterwards.

---

## Real upstream speed (adaptive bitrate)

The pre-buffer and the read-ahead fill the warm cache before the player asks,
so a player timing its own downloads measures the LAN, climbs to the top
variant and, after a seek on a slow CDN node, waits seconds per segment. The
server meters every upstream segment fetch per CDN host (time with at least
one fetch in flight, so parallel fetches add up; window of ~20 s of transfer
time, forgotten after 5 minutes idle) and hands the result to the player:

- **`X-Mycelium-Upstream-Kbps`** on every `/proxy/segment.ts` response,
  warm-cache hits included (listed in `Access-Control-Expose-Headers`).
  Absent until there is a measure (≥ 0.5 s and 64 KB of transfer).
- **`GET /proxy/upstream?uid=<uid>`** — `uid` is the playback session token
  already in every proxied URL. Answers
  `{"kbps": 3300, "max_height": 720}`: `max_height` is the tallest variant of
  the session's master whose `BANDWIDTH × 1.3` the rate carries (the lowest
  variant when none does; `0` = no measure or no master yet). 404 for an
  unknown session. No signature needed; rate-limited like the proxy.

The pre-buffer's fetches are metered too, so the first answer after
`ResolveStream` already reflects the CDN. Client use: poll every few seconds
while playing (and right after a seek) and cap the automatic quality to
`max_height`; an explicit quality chosen by the user still wins. mpv (no ABR
of its own) switches track the same way.

## Errors — gRPC status codes

Backend failures are mapped (`wrapInternal`, `internal/pileus/media_handler.go`)
so the client can pick a message and decide whether to retry:

| code | when | message | client |
|---|---|---|---|
| `FailedPrecondition` | the plugin returned `nil, "msg"` | the plugin's `msg`, verbatim (written for the user) | show it, no retry |
| `DeadlineExceeded` | entrypoint exceeded its time budget | "La sorgente non ha risposto in tempo, riprova" | no automatic retry |
| `Unavailable` | no free Lua state (plugin busy) | "Sorgente occupata, riprova tra poco" | Pileus retries once |
| `NotFound` | plugin not loaded / not running | "Plugin non disponibile" | — |
| `Internal` | anything else | technical text | — |

`UpdateProgress` / `DeleteProgress` return `Internal` on a storage failure.

## One device playing per profile

A profile plays on one device at a time; browsing is never limited.

- **`ResolveStream` → `ABORTED`** (reserved for this): "questo profilo è già
  in riproduzione su «TV salotto»". Offer "Guarda qui" and resolve again with
  `take_over = true`: playback moves to this device immediately.
- **The device that lost it** learns it on its next `/proxy` fetch (HTTP 409,
  body "riproduzione spostata su «Telefono»" — within seconds for live) and on
  its next `UpdateProgress` (`playback_elsewhere = true`, `playing_on` = the
  device name — every 15 s for VOD). Stop the player and say so; don't retry
  or take it back by itself.
- **`ReleasePlayback`** when the player closes: the hold goes at once, so
  moving to another device never waits. Without it, the hold lapses ~90 s
  after the last activity.

## Warm resolve (`WarmStream`)

`WarmStream(plugin_id, stream_id)` runs the plugin's `resolve_stream` ahead of
Play, so the Play only waits for the pre-buffer. Call it, fire-and-forget,
when the user settles on a details page or an episode (the stream Play would
pick), never from the home, search or carousel scrolling. It returns at once:

| outcome | meaning |
|---|---|
| `started` | the resolve runs in the background |
| `joined` | that stream is already being resolved |
| `skipped` | `reason`: `disabled` (plugin without `warm_resolve`, or switched off), `busy` (another warm, or a Play resolving), `browser_busy`, `budget` (per-plugin hourly cap), `recent` (warmed or played in the last 30 min) |

No playback lease, no session, no segments. A Play arriving while the warm
still runs joins it (progress included) instead of extracting a second time.
A warm always runs to the end and fills the plugin's cache; a Play's resolve
stops when every caller waiting on it has backed out. A server without the RPC answers `UNIMPLEMENTED`: stop warming for the
session. Other errors: ignore.

## Resume from Continue Watching

`ResolveRequest.start_position_sec` (seconds, 0 = from the start): send the
resume point. The server's pre-buffer then warms the segment containing it
(plus the fMP4 init section) instead of the first segments, so the player's
start from that point is served from cache. The client must still *open* the
player at that position (mpv `start`, ExoPlayer seek before prepare) rather
than start at 0 and seek on the first position tick — that is what shows the
first frame before jumping. Ignored for live streams.

## Offline downloads

Prepared on the server (`internal/downloads`), then fetched by the device.

- **Availability**: a plugin lists the `download` capability in `ListPlugins`
  only if its manifest opts in *and* the server has ffmpeg (not needed for
  music and podcast plugins). Live streams are never downloadable, nor are
  non-HLS sources outside music and podcasts (see "Songs and episodes").
- **`GetDownloadOptions(plugin_id, stream_id)`** → `available` (+
  `unavailable_reason` to show as-is), `duration_sec`, `variants` (best
  first, each with `estimated_bytes`, `label`, `bandwidth_is_peak` = estimate
  is an upper bound), separate `audio` and `subtitles` tracks, plugin hints
  (`plugin_note`, `plugin_notice`, `preferred_hours`, `quality_below_usual` +
  `usual_max_height`), `server_free_bytes`, `bytes_per_sec` (past downloads,
  0 = unknown) and `retention_days`. Total estimate = variant + each chosen
  audio track (subtitles ≈ 0).
- **`CreateDownload`**: ids from the options (they encode criteria, so a
  scheduled job re-matches them on a fresh resolve hours later), optional
  `not_before` / `use_preferred_hours`, plus display metadata (title, series,
  poster, season/episode) so the list works offline. Refused with
  `FailedPrecondition` (message for the user) when it doesn't fit the server
  quota/disk margin or isn't downloadable.
- **`ListDownloads`** (poll every few seconds on the downloads page):
  `status` = `queued | scheduled | running | completed | failed | canceled`,
  `progress` 0..1, sizes, `scheduled_for`, `expires_at`, and for completed
  ones `file_url` — signed, valid ~24 h (list again for a fresh one), HTTP
  `Range` supported (resumable device download; a TV can play it directly).
  Container: Matroska with every chosen audio/subtitle track inside.
- **`CancelDownload` / `DeleteDownload`**: on the caller's own downloads.
  Deleting on the server doesn't touch copies already on devices.
- Downloads belong to the active profile (device without one); the profile
  PIN rules apply as for every other call.
- **Whole season**: `CreateDownloads(plugin_id, items[], variant_id,
  audio_ids, subtitle_ids, …)` — ids from one episode's options apply to all
  (they are criteria); returns every item plus `estimated_total_bytes`. Only
  the first item is probed up front; an episode that turns out not
  downloadable fails on its own when its turn comes. No subscriptions: new
  episodes are never added by themselves.
- **Status `paused`**: the server holds downloads while someone is watching
  (setting, on by default) and resumes by itself; a restart also resumes from
  the segments already fetched.
- **Shared files**: two profiles asking for the same stream with the same
  choices share one server file (`shared = true`); deleting one download
  keeps the file while the other still uses it.
- **`upgrade_if_better`** (CreateDownload/CreateDownloads): if the file comes
  out below the quality this source usually reaches, the server retries in
  the recommended hours (max 3 times) and replaces the file only with a
  better one — `upgrade_pending` while it's trying.
- **`preferred_hours_source`**: `plugin` (manifest) or `learned` (the server
  noticed the source serves its best quality in those hours).
- **`AckDownloadFetched(download_id)`**: call it once the device has the
  whole file. With the server option "delete after the device fetched it"
  the server copy goes (`fetched = true` otherwise).

- **Songs and episodes**: a music/podcast plugin's stream that is one plain
  audio file is kept as the source serves it. The options hold a single
  variant and no tracks; `variant_id` may be empty. `container` is the real
  format, told from the bytes (`webm`, `m4a`, `mp3`, `ogg`, `aac`, `flac`,
  `wav`, `mka`, `mp4` for a video podcast), and is the extension in
  `file_url`; it is **empty until the download is completed**. An album goes
  through `CreateDownloads` (max 200 items a call): each song is resolved
  only when its turn comes, one at a time with a few seconds in between, next
  to the video downloads rather than behind them. They wait while someone
  watches a video, not while someone listens.

## Logo readability (`logo_meta`)

`CatalogItem`, `MovieDetails`, `SeriesDetails` and `MyListItem` carry
`logo_meta` next to `logo_url`, filled by the core (never by plugins). The
first response with a new logo has it unset (the core measures it in the
background, once per URL, cached 30 days); later ones have it. `logo_url`
itself is passed through unchanged.

- `edges`, `backdrop_mean`, `backdrop_high`: what the halo rule below needs.
- `halo`: the older hint, `"light"` when the logo as a whole is mostly dark.
  It looks at no background; only for a response without `edges`.
- `width`/`height`: the measured image's size, for the aspect ratio.
- `color`: dominant colour, 0xRRGGBB.
- Unset `logo_meta`: fall back to the legacy `url|w|h|dark` suffix some
  plugins still put in `logo_url` (`logoDark`, `logoRenderSize`), else no
  halo.
- The logo is measured at the URL the plugin gave, SVG included (drawn to
  a raster for the measurement only): a plugin hands out SVG logos as they
  are, and clients draw them as vectors.

### Halo rule

A halo is drawn only when the logo's contour does not stand out from what is
really behind it: the title's picture, darkened by the client's own gradient.
The reference is `internal/logometa/halo.go`; a port must reproduce
`internal/logometa/testdata/halo_cases.json` (strength within 0.01).

1. **Picture.** `backdrop_mean` / `backdrop_high` (average and 90th percentile
   luminance) describe the box where a TV home draws the logo — left 2.9% to
   30.2% of the screen, top 8.5% to 22.5% — in 3 columns x 2 rows, row by row.
   For third `i` (0-2) of a logo drawn `w` wide (share of the screen) the centre
   is `x = 0.0292 + w * (i + 0.5) / 3`, its column
   `min(2, floor((x - 0.0292) / 0.273 * 3))`; take the average of the two rows'
   means and the larger of their highs. They describe the picture the card
   carries (`fanart_url`, `catalog_bg_url`, `poster_url`, in the clients'
   order): ignore them when another one is on screen.
2. **Gradient.** The opacity `a` of the client's black gradient at `x` darkens
   both: `under(L, a)` = back to sRGB, times `1 - a`, to luminance again.
   Several gradients: `1 - (1-a1)(1-a2)`. Android TV: over the left 60% of the
   screen, 0.933 / 0.667 / 0.055 / 0 at 0 / 0.504 / 0.917 / 1. Vega and Samsung:
   `heroVignette` and `heroMeta`. The bottom fades do not reach the logo.
   *Hardware modesto*: no picture, no gradient, both values are 0.0088
   (`#181528`).
3. **No `backdrop_*`** but a picture on screen: use 0 and 1 before the gradient.
   No picture at all: the flat colour drawn.
4. **What is lost.** For a luminance `L` of the contour on a background `B`,
   `c = (max + 0.05) / (min + 0.05)` and `lost = clamp(2.5 - c, 0, 1)`. For each
   third: `(1 - outline)` times the sum of `lum_low` x 0.25, `lum_mid` x 0.5,
   `lum_high` x 0.25, each as the average of its `lost` on mean and on high.
   Skip thirds with `share` < 0.08, and the whole rule when `coverage` >= 0.97
   (a logo with a plate of its own).
5. **Result.** Strength = the largest of the three thirds, no halo under 0.20.
   The halo is light when at least 60% of what is lost (each term weighted by
   `share`) comes from luminances under 0.075, else dark. A light halo on a
   coloured logo is capped at 0.25 — coloured: the largest and the smallest
   channel of `color` are at least 64 apart. A bright rim around a red word is
   the first thing seen; a black word needs it.
6. **Drawing.** The logo's shape in one colour (light: `#F2F2F0`), blurred with
   a sigma of 1.7% of its width, at opacity `0.15 + 0.75 * strength`.

`backdrop_*` is often empty, and step 3 is then the normal path: the core skips
the background of a logo whose answer is the same on any picture, measures none
at all on a low-end server, and postpones it while somebody is watching. The
server draws no halos: a low-end client replaces the blur of step 6 with a plain
gradient of the same colour and opacity. A live home centres its logos and has no left
gradient: the measured box is not where they are, keep the old behaviour there.

## La mia lista (`GetMyList` / `SetMyListItem`)

Titles a profile saved to watch later, per profile (the device for a client
with no profile), newest first, capped at 500 (oldest dropped). The client
sends the card it already has (`MyListItem`, with `extra` holding the same keys
as `CatalogItem.extra`); the plugin is never asked. `in_list=true` adds or
refreshes and keeps the original `added_at`; a blank field never overwrites a
stored one. `in_list=false` removes; only `plugin_id`/`media_id` matter. Both
are idempotent. A client on a server without the RPCs gets `UNIMPLEMENTED` and
hides the feature.

## Playlists (`GetPlaylists`, `GetPlaylist`, `SavePlaylist`, `AddToPlaylist`, `DeletePlaylist`)

A profile's own playlists of songs, each belonging to one plugin, with the
cards the client sent (`CatalogItem`). `GetPlaylists` answers summaries, last
changed first; only `GetPlaylist` carries the songs. `SavePlaylist` without an
id creates; with one it renames, and replaces the songs when `set_items` is
set (reorder, remove). `AddToPlaylist` appends and skips songs already there.
At most 3000 songs a playlist and 300 playlists a profile
(`RESOURCE_EXHAUSTED`). Another profile's playlist is `NOT_FOUND`. A playlist
can change behind the client: the dashboard renames, deletes and imports, so
reload when a screen opens. A server without the RPCs answers `UNIMPLEMENTED`.

Importing happens in the dashboard only (Playlist page): CSV files and zips
of them, a link, OPML for podcasts. What it asks of plugins is in
plugin-sdk.md, "Imports".

## New episodes (`GetNewEpisodes`, `badge`)

Once a day the server asks each plugin for the details of the series some
profile follows (in La mia lista as a series, or watched in the last 90 days)
and keeps the latest episode out (`SeriesDetails.latest_episode`) with the
time it first saw it. `GetNewEpisodes` lists, for the calling profile, the
series whose latest episode came out after the profile last watched them (or
added them, if never watched) and is past where it got to — for 14 days, or
until it is watched. A "Nuovi episodi" row on the home is that list.

Each `NewEpisode` carries `item`: the series' card as its details gave it at
the last check (backdrop in `extra.fanart_url`, `extra.plot`,
`extra.genres`, logo, rating), with `id = series_id` and `badge =
"new_episode"` — draw it like any other card. It is absent for a series not
yet checked with details: fall back to `title` and `poster_url`.

The same series carry `badge = "new_episode"` on `ContinueWatchingItem` and
`MyListItem`; empty otherwise. The first check of a series never flags
anything (what was out then is not news), and a plugin that doesn't report
`latest_episode` never does.

Card badges from plugins (`CatalogItem.badge`): `"new"` (added recently),
`"new_episode"` (a new episode came out recently). Ignore unknown values.
`CatalogItem.rank` + a catalog with `style_hint: "ranked"`: a Top 10 row —
the number shown is `rank` when > 0, else the card's place; at most 10 cards,
no further pages.

## Episode numbering (`episode_numbering`, `SeasonInfo.kind`)

`SeriesDetails.episode_numbering` says how to label an episode:

| value | label | `season_number` is |
|---|---|---|
| `SEASONAL` | "S2 · E5" | the season |
| `ABSOLUTE` | "Ep. 350" | the index of a block of episodes |
| `UNSPECIFIED` | client's own rule (older servers/plugins) | — |

The same field rides on everything that shows an episode number without the
details at hand: `CatalogItem` (episode cards, calendar items, series cards),
`EpisodeInfo`, `EpisodeDetails`, `LatestEpisode`, `NewEpisode` (from the
series' last check), `ContinueWatchingItem` (as last sent with
`ProgressRequest`), `DownloadInfo` (as sent with `CreateDownload(s)`). Send
the series' value in `ProgressRequest.episode_numbering` and
`CreateDownloadRequest`/`CreateDownloadItem.episode_numbering`; UNSPECIFIED
never overwrites a stored value.

With `ABSOLUTE`, `SeasonInfo.kind = EPISODE_RANGE` and
`first_episode`/`last_episode` describe each block ("Ep. 1–100"); `number`
stays the block index (1, 2, 3…), so moving to the next block works as with
seasons.

## Release calendar (`GetCalendar`)

`GetCalendar(from, to, plugin_id?, followed_only?)`: releases between two
dates ("YYYY-MM-DD", inclusive; default today + 6 days, at most 31), from
every plugin with a `calendar` entrypoint, sorted by `release_at` (RFC 3339
with offset; `all_day` = only the date is known — show no time). Group by
day in the device's time zone.

- `available`: the title is already playable; otherwise it is only expected
  ("Previsto") — open its details only when available.
- `followed`: the profile follows the series (La mia lista or watched); with
  `followed_only` only those come back ("Solo le mie").
- `series_id`: the series' media id for an episode (to open the series).
- `failed_plugins`: plugins that didn't answer — show what came back, and a
  quiet note.

## Remote control (`PollRemote`, `SendRemoteCommand`, …)

A phone (app or PWA) drives a Pileus TV on the same mycelium — never phone →
TV directly. **Long polls**, no streams (the Vega gRPC-web client reads a
response only when it ends): the server holds the call until there is
something, or ~25 s. Set the client deadline above that (35 s). In memory
only (`managers.RemoteHub`): a restart forgets it, the TVs' next poll brings
it back.

**TV** (the app open, inside a profile; stop in the background):
- `PollRemote(after_seq, state, platform, navigation)` in a loop. Returns
  the commands with `seq > after_seq` as soon as there are any (oldest
  first), else none after ~25 s; `seq` = the newest for this TV — lower
  than `after_seq` means the server restarted: start again from 0. The poll
  is also the heartbeat (listed while seen in the last 40 s) and carries the
  `state`.
- `ReportRemoteState(state)` on a change a phone shows (play/pause, episode,
  tracks, mute) and every few seconds while a player is open (position).
- `platform`: `androidtv` | `vega` | `desktop` | `webtv`. `navigation`: the
  TV can press the arrows/OK/Back for the phone (Android TV yes, Vega no).
- `state.text_input`: a search field can take `text` now (false with a
  player open).
- Commands expire after 30 s if not picked up.

**Phone**:
- `ListRemoteTargets()`: the TVs online (not the caller), by name, with label, platform, navigation and last state; `lan` = this
  caller may send commands (home network or Tailscale).
- `SendRemoteCommand(target, command)`: `delivered` false with `reason`
  `not_lan` | `offline` | `self` | `rate_limited` (20/s) | `empty` |
  `not_allowed` (another profile, see Profiles). The
  server fills `seq`, `from_device_id`, `from_label`, `profile_id` from the
  caller's token.
- `WatchRemoteState(target, after_version)`: the state when newer than
  `after_version` (0 = at once), else on the next change or after ~25 s;
  `online` false once the TV stops polling.

**Profiles** (`RemoteTarget.access`, `WatchRemoteStateResponse.access`):
the TV's profile is the `x-profile-id` of its polls (none = the picker).
- `OPEN`: the TV is on the caller's profile, or on the picker — full state,
  every command.
- `LOCKED`: another profile. The state carries only `profile_name` (show
  "in uso da <nome>"), commands answer `not_allowed`. The phone can ask with
  `RequestRemoteAccess(target)` → `PENDING`.
- The TV receives a command with `access_request` (`from_label`,
  `from_profile_name`, `from_device_id`): show "<from_label> (<profilo>)
  vuole usare il telecomando — Consenti / Rifiuta" and answer
  `AnswerRemoteAccess(from_device_id, allow)` within 60 s (later:
  `FAILED_PRECONDITION`). A TV that ignores it leaves the phone `PENDING`
  until it expires (60 s) back to `LOCKED`.
- `GRANTED`: that phone (that device only) sees and drives the TV while the
  TV stays on the same profile and the phone keeps using it (2 h from its
  last command). `DENIED`: the TV said no; a new request is possible after
  60 s.
- `UNSPECIFIED`: an older server without these rules — treat as `OPEN`.

`state.backdrop` / `RemotePlay.backdrop`: a landscape image of what is
playing (the episode still, else the backdrop) for the phone's remote; the
TV fills it, the phone falls back to `poster`.

**Home network or Tailscale**: commands are accepted from a private source
IP that reached the server at a local address (private IP, `.local`, bare
host name), or from a Tailscale source IP (100.64/10, fd7a:115c:a1e0::/48)
that dialed the server's tailnet address or MagicDNS name (`*.ts.net`, or its
short form). Through a public domain (a reverse proxy): `not_lan`, even at
home behind split DNS — on the safe side.

Commands (`RemoteCommand.cmd`): `action` (`REMOTE_PLAY/PAUSE/TOGGLE/STOP/
NEXT/PREVIOUS/MUTE/UNMUTE`, and `REMOTE_KEY_UP/DOWN/LEFT/RIGHT/OK/BACK/HOME`
for `navigation` TVs), `seek_to` / `seek_by` (seconds), `audio_id`,
`subtitle_id` (`""` = off), `text` (replaces the search query, ≤256 chars),
`play` (`RemotePlay`: open this source on the TV — the fields of a Continue
Watching resume; the TV rebuilds the episode list itself; `plugin_id` and
`stream_id` required), `REMOTE_SKIP` (presses the skip prompt the state's
`skip_label` names).

## Away from home (`GetServerInfo`)

With *Accesso da fuori casa* on, or a Tailscale already on the machine
([remote-access.md](remote-access.md)), the server also answers on its tailnet. `AuthService.GetServerInfo` (device JWT
required, never on `/pileus/info`) returns `remote_host` (the Tailscale IPv4,
so it works with MagicDNS off), `remote_grpc_port`, `remote_http_port` and
`remote_fqdn`: from mycelium's own node or, when there is none, from a
Tailscale already running on the machine (see remote-access.md); all
empty/zero when there is neither.
The tailnet serves the same gRPC port with the same pinned TLS certificate
and the same HTTP port, so the fingerprint and `/pileus/info` checks pass
unchanged, and `/proxy` URLs come back on the address the client dialed.

Pileus (native builds) calls it at every start and after pairing and stores
`remote_host` as `DeviceSession.vpnHost`, the candidate `resolveGrpcHost`
already races: at home UDP discovery or the saved LAN IP win, away from home
with the Tailscale app on the tailnet address does. An empty answer clears
it; `UNIMPLEMENTED` (older server) or any error leaves it alone. The web build
doesn't call it: it is installed from `https://<fqdn>/app/` and always talks
to its own origin.

## What the device can play (`x-client-caps`)

Pileus sends, on every request, a metadata header describing what the device
can show:

```
x-client-caps: hdr=1;hevc=1;h=2160;a=aac,ac3,eac3
```

- `hdr` — the screen shows HDR10 (`1`/`0`);
- `hevc` — hardware HEVC Main10 decoding (`1`/`0`);
- `h` — the tallest picture worth sending: the screen's height (2160 on a 4K
  TV, the short side on a phone, 1080 on a PC);
- `a` — the audio codecs it decodes, comma-separated (`aac`, `ac3`, `eac3`,
  `mp3`…); left out when unknown.

Plugins read it with `mycelium.context.client_caps()`; a media-server plugin
uses it to send the original file only to devices that can show it, and a
transcode tailored to the device (SDR, lower resolution, H.264) to the
others. The server keeps resolves of devices with different values apart.
Without the header (older apps) plugins fall back to their own settings.

## Plugin result conventions the server relies on

- `get_streams`: an explicit list — even empty — is returned as-is (empty =
  "nothing to play"); only `nil` means a single implicit source
  `{id = media_id}`.
- `StreamSource.path` (optional): the source's place in a tree of choices,
  outermost first and ending with its own name (`["Channel A", "Server 2"]`).
  A client shows one level at a time: a group is the sources sharing that
  prefix, and choosing a group plays its first source. The list order is the
  plugin's preference: when a source fails, try the next one in the list —
  the rest of the same group first. Without `path`, a flat list of `label`s
  (which stays a full name for clients that ignore `path`).
- `get_catalog` / `browse`: returning `{items = {...}, has_more = bool}`
  makes the server pass the plugin's `has_more` through; a plain array is a
  single page (`has_more = false`), so clients stop paging.
- On an upstream failure return `nil, "msg"`, not an empty list. Empty
  catalog pages are not cached, and a zero count hides a carousel for at
  most 2 minutes, but an error is still the honest answer.
- `resolve_stream`: `headers` / `extra` may be empty tables.
- Long single steps are fine (keep-alive above), but narrate phases with
  `mycelium.progress` so the user sees what is happening.

---

## Config knobs (admin settings / env)

All optional, all with sane defaults. Settable via the admin settings store
(prefix `prebuffer_` is allow-listed) or `MYCELIUM_<UPPER>` env var.

| key                        | env                              | default    | meaning |
|----------------------------|----------------------------------|------------|---------|
| `prebuffer_enabled`        | `MYCELIUM_PREBUFFER_ENABLED`      | `true`     | master off-switch |
| `prebuffer_segments_vod`   | `MYCELIUM_PREBUFFER_SEGMENTS_VOD` | `3`        | segments to pre-fetch for VOD |
| `prebuffer_segments_live`  | `MYCELIUM_PREBUFFER_SEGMENTS_LIVE`| `1`        | segments to pre-fetch for live (0 = skip for live) |
| `prebuffer_max_wait_ms`    | `MYCELIUM_PREBUFFER_MAX_WAIT_MS`  | `8000`     | hard cap on the whole pre-buffer; `{result}` is sent anyway on hit |
| `prebuffer_max_bytes`      | `MYCELIUM_PREBUFFER_MAX_BYTES`    | `12000000` | stop pre-fetching once this many segment bytes are buffered |
| `prebuffer_cache_mb`       | `MYCELIUM_PREBUFFER_CACHE_MB`     | `96`       | ceiling of the shared warm-segment cache (LRU, ~3 min TTL) |
| `prebuffer_readahead_secs` | `MYCELIUM_PREBUFFER_READAHEAD_SECS` | `45`     | during VOD playback, media seconds fetched ahead of each segment request into the warm cache, so a slow CDN miss is absorbed before the player needs it (0 = off) |

Warm resolve: `warm_resolve_enabled` (default on) and `warm_resolve_per_hour`
(per-plugin budget, default 20; 0 = none), both in the dashboard
(Sistema → Preparazione anticipata), with the counters.

Cancellation: the pre-buffer inherits the RPC's `context.Context`. If the user
backs out of the player mid-resolve, it stops promptly and the RPC returns the
context error instead of a `{result}`.

Scope: HLS only. Progressive (non-HLS, non-`direct_stream`) resolves keep
today's behaviour (blind spinner for the download phase) — an uncommon path.

---

## Proposed follow-up — structured percentage (Option B, NOT yet applied)

The pre-buffer engine already computes `done / total` segments and bytes.
Surfacing that as a determinate bar in Pileus needs two new **optional** fields
on `ResolveProgress`, applied **atomically with regeneration in both repos**
(`mycelium-core/third_party/stipes-sdk/proto/media.proto` and
`pileus-player/proto/media.proto` — keep them byte-identical):

```proto
message ResolveProgress {
  string message = 1;
  string status  = 2;
  double percent = 3;   // 0..100 for a determinate phase; -1 / unset = indeterminate
  string detail  = 4;   // optional, e.g. "3/8 segmenti" or "1.4 MB/s"
}
```

Regen commands (run in the devcontainer — `protoc v3.21.12`,
`protoc-gen-go v1.36.11`, and for Dart `dart pub global activate protoc_plugin`):

```
# mycelium-core
scripts/regen-proto.sh

# pileus-player
protoc -I proto --dart_out=grpc:lib/core/grpc/generated proto/media.proto
```

Server side is then a ~5-line change in
`internal/pileus/prebuffer.go`: the `emit` closure already has
`p.Done / p.Total` — set `Percent = 100*done/total` and
`Detail = "<done>/<total> segmenti"` on the `ResolveProgress` it builds.
`message` stays populated, so older clients are unaffected. Kept out of this
change set only because the two proto trees can't be regenerated from the
current host toolchain.

---

## LAN discovery (UDP :51900)

How a Pileus client finds mycelium's current address without any config —
robust to the server's LAN IP changing (dynamic DHCP, container reassignment)
and to mDNS being unavailable.

**Server** (`internal/api/discovery.go`, `StartDiscovery`): listens UDP4 on
`:51900`. A datagram whose entire payload is exactly `MYCELIUM_DISCOVER_V1`
gets a JSON reply sent back to the sender:

```json
{ "name": "Mycelium", "version": "1.0.9", "http_port": 8000,
  "grpc_port": 50051, "setup_done": true,
  "grpc_tls": false, "grpc_tls_fingerprint": "" }
```

The client reads the **source IP of the reply** as mycelium's address (not any
field in the body). Anything other than the exact magic is dropped silently.
Replies are rate-limited to one per source IP per 400 ms.

Same payload shape as `GET /pileus/info` (the HTTP path used once the IP is
already known) — keep the two in sync via `discoveryInfo()`.

**Client** (`pileus-player/lib/core/grpc/host_resolver.dart`,
`_discoverViaBroadcast`): binds an ephemeral UDP port, enables broadcast,
sends the magic to `255.255.255.255:51900` and to each interface's
assumed-/24 broadcast, 3 bursts over ~1 s, and takes the first
`{"name":"Mycelium"}` reply's source IP. It races the existing TCP probe of
saved/`mycelium.local`/env/loopback candidates in `resolveGrpcHost`; the UDP
answer wins if it is also TCP-reachable on `grpc_port`.

Deployment: `network_mode: host` (the prod compose) is required for broadcast
to reach the container; bridge mode must publish `51900/udp` (dev compose
does). Known gaps: Android may drop inbound broadcast without a
`WifiManager.MulticastLock` on some OEMs (TCP fallback still works); iOS shows
the local-network permission prompt (already triggered by the TCP LAN probe).
