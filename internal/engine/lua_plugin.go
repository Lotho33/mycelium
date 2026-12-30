package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"mycelium/internal/core"
	"mycelium/internal/managers"

	"github.com/robfig/cron/v3"
	lua "github.com/yuin/gopher-lua"
	"gopkg.in/yaml.v3"
)

// ─────────────────────────────────────────────────────────────────────────────
// LuaManifest — manifest.yaml schema
// ─────────────────────────────────────────────────────────────────────────────

type LuaManifest struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Author      string `yaml:"author"`
	Description string `yaml:"description"`
	Icon        string `yaml:"icon"`
	// MinCore is the oldest core version the plugin works with ("1.9.0").
	// Optional: a core older than that refuses to load it, with a clear
	// error, instead of failing later on an SDK call it doesn't have.
	MinCore string `yaml:"min_core"`
	// PoolSize controls how many concurrent Lua VMs are kept for this plugin.
	// Defaults to 2. Increase only for plugins with high parallel traffic.
	PoolSize int `yaml:"pool_size"`
	// DirectEgress opts the plugin out of VPN routing: its calls use the server's
	// own connection. By default every call (HTTP, browser, HLS relay) goes
	// through the configured egress and fails closed without one.
	DirectEgress bool `yaml:"direct_egress"`
	// VPNOptional lets the operator route only the video flow (streams/resolve
	// and the HLS relay) of a DirectEgress plugin through the VPN, via a
	// synthetic "vpn_enabled" setting.
	VPNOptional bool `yaml:"vpn_optional"`
	// DirectStream hands the resolved URL to the player as-is, bypassing the
	// HLS proxy — for sources the player can reach directly (e.g. a LAN media
	// server with native Range support).
	DirectStream bool `yaml:"direct_stream"`
	// Segments: how the source packs its media segments, for the HLS proxy
	// (see core.SegmentUnwrap). Invalid rules are dropped at load.
	Segments struct {
		Unwrap []core.SegmentUnwrap `yaml:"unwrap"`
	} `yaml:"segments"`
	// Playlist: how the source seals its media playlists' segment URIs, for
	// the HLS proxy (see core.PlaylistSeal). An invalid rule is dropped at load.
	Playlist struct {
		SealedURIs *core.PlaylistSeal `yaml:"sealed_uris"`
	} `yaml:"playlist"`
	// WarmResolve declares that resolve_stream caches its result, so running it
	// ahead of Play (MediaPipeline.WarmStream) makes the Play itself instant.
	// It also adds a synthetic "warm_resolve" setting (on by default). Without
	// a resolve cache a warm would only double the requests to the site.
	WarmResolve bool `yaml:"warm_resolve"`
	// ShareLive: Plays of a live stream already being watched reuse its
	// resolved link, so the proxy fetches the stream once for all of them. On
	// unless set to false: for a site that ties a link to one viewer (a
	// per-session token) rather than to this server.
	ShareLive *bool `yaml:"share_live"`
	// Download opts the plugin into offline downloads (internal/downloads).
	Download    LuaManifestDownload `yaml:"download"`
	Settings    LuaManifestSettings `yaml:"settings"`
	Exposes     LuaManifestExposes  `yaml:"exposes"`
	Entrypoints map[string]string   `yaml:"entrypoints"`
	Tasks       []LuaManifestTask   `yaml:"tasks"`
}

type LuaManifestSettings struct {
	Global []LuaSettingField `yaml:"global"`
}

type LuaSettingField struct {
	ID       string `yaml:"id"`
	Label    string `yaml:"label"`
	Type     string `yaml:"type"` // "string" | "password" | "number" | "bool"
	Required bool   `yaml:"required"`
	// Default is the value in effect while none is stored ("" = none).
	Default string `yaml:"default"`
}

type LuaManifestExposes struct {
	Capabilities []string        `yaml:"capabilities"`
	Catalogs     []LuaCatalogDef `yaml:"catalogs"`
}

type LuaCatalogDef struct {
	ID              string `yaml:"id"                  json:"id"`
	Name            string `yaml:"name"                json:"name"`
	Type            string `yaml:"type"                json:"type"` // "movie" | "series" | "live" | "music" | "audiobook" | "vod_clip"
	CacheTTLSeconds int32  `yaml:"cache_ttl_seconds"   json:"cache_ttl_seconds"`
	// AutoHideWhenEmpty: ListPlugins omits the catalog while its last page-1
	// fetch returned no items.
	AutoHideWhenEmpty bool `yaml:"auto_hide_when_empty" json:"auto_hide_when_empty"`
	// SectionKind: "carousel"|"grid" layout hint; "" = client default.
	SectionKind string `yaml:"section_kind" json:"section_kind"`
	// StyleHint: free-form presentation hint within SectionKind (e.g. "featured"|"compact").
	StyleHint string `yaml:"style_hint" json:"style_hint"`
	// CardLayout: "" (poster, 2:3) | "landscape" (16:9).
	CardLayout string `yaml:"card_layout" json:"card_layout"`
	// DisableHeroBackground: never use this catalog's artwork as the home hero
	// background.
	DisableHeroBackground bool `yaml:"disable_hero_background" json:"disable_hero_background"`
}

type LuaManifestTask struct {
	Function string `yaml:"function"`
	// Cron: "@every <dur>", a cron expression, or "" for a manual-only task
	// (run from the dashboard, never scheduled).
	Cron string `yaml:"cron"`
	// LiveRefresh lets the client trigger the task on demand
	// (PluginService.TriggerRefresh), besides its schedule.
	LiveRefresh bool `yaml:"live_refresh"`
	// TimeoutSec overrides defaultEntrypointTimeout for this task (max 15 min;
	// 0 = default).
	TimeoutSec int `yaml:"timeout_seconds"`
}

// Entrypoint name constants matching the MediaPipeline gRPC methods.
const (
	EPGetCatalog       = "catalog"
	EPGetCatalogList   = "catalog_list"
	EPSearch           = "search"
	EPGetSearchFilters = "search_filters"
	EPGetDetails       = "details"
	EPBrowse           = "browse"
	EPGetStreams       = "streams"
	EPResolveStream    = "resolve"
	EPCalendar         = "calendar"
)

// isVideoFlowEntrypoint reports whether ep touches the video CDN (streams,
// resolve): for a direct_egress + vpn_optional plugin these are the only
// entrypoints that follow the selected egress.
func isVideoFlowEntrypoint(ep string) bool {
	return ep == EPResolveStream || ep == EPGetStreams
}

// ─────────────────────────────────────────────────────────────────────────────
// PluginStatus — runtime state of a Lua plugin, exposed to Pileus via ListPlugins.
// ─────────────────────────────────────────────────────────────────────────────

// StatusLabel constants used by plugins and the core.
const (
	StatusReady       = "ready"
	StatusSyncing     = "syncing"
	StatusNeedsConfig = "needs_config"
	StatusError       = "error"
)

type PluginStatus struct {
	Label  string `json:"label"`  // StatusReady | StatusSyncing | StatusNeedsConfig | StatusError
	Detail string `json:"detail"` // human-readable
}

// pluginStatusKey returns the Redis key for a plugin's runtime status.
func pluginStatusKey(pluginID string) string {
	return "mycelium:plugin:" + pluginID + ":status"
}

// ─────────────────────────────────────────────────────────────────────────────
// PluginHealth — reachability derived from task outcomes: every task run
// updates it, and reachableFailureThreshold consecutive failures mark the
// plugin unreachable until the next success.
// ─────────────────────────────────────────────────────────────────────────────

const reachableFailureThreshold = 2

type pluginHealth struct {
	LastOkUnix          int64 `json:"last_ok_unix"`
	ConsecutiveFailures int   `json:"consecutive_failures"`
}

func pluginHealthKey(pluginID string) string {
	return "mycelium:plugin:" + pluginID + ":health"
}

// parsePluginHealth decodes a stored health record; an unparsable value reads
// as "no task has run yet", like a missing key.
func parsePluginHealth(raw string) pluginHealth {
	var h pluginHealth
	_ = json.Unmarshal([]byte(raw), &h)
	return h
}

func (m *LuaPluginManager) getHealth(pluginID string) pluginHealth {
	if managers.Redis == nil {
		return pluginHealth{}
	}
	raw, err := managers.Redis.Get(context.Background(), pluginHealthKey(pluginID))
	if err != nil || raw == "" {
		return pluginHealth{}
	}
	return parsePluginHealth(raw)
}

// RecordTaskResult updates pluginID's health after a task run. Callers
// already serialize task execution per plugin, so no extra lock is needed.
func (m *LuaPluginManager) RecordTaskResult(pluginID string, ok bool) {
	if managers.Redis == nil {
		return
	}
	h := m.getHealth(pluginID)
	if ok {
		h.LastOkUnix = time.Now().Unix()
		h.ConsecutiveFailures = 0
	} else {
		h.ConsecutiveFailures++
	}
	b, err := json.Marshal(h)
	if err != nil {
		return
	}
	_ = managers.Redis.Set(context.Background(), pluginHealthKey(pluginID), string(b), 0)
}

// GetReachability reports whether pluginID is considered reachable and when
// it last succeeded (true, 0 when no task has run yet).
func (m *LuaPluginManager) GetReachability(pluginID string) (reachable bool, lastOkUnix int64) {
	h := m.getHealth(pluginID)
	return h.ConsecutiveFailures < reachableFailureThreshold, h.LastOkUnix
}

// PluginReachability is the batched form of GetReachability's two results.
type PluginReachability struct {
	Reachable  bool  // fewer than reachableFailureThreshold consecutive failures
	LastOkUnix int64 // 0 when no task has run yet
}

// GetReachabilityBatch reports reachability for several plugins in one MGET
// instead of one GET per plugin. A plugin with no stored health is reachable
// and has never run yet, exactly like GetReachability on a fresh plugin.
func (m *LuaPluginManager) GetReachabilityBatch(pluginIDs []string) map[string]PluginReachability {
	out := make(map[string]PluginReachability, len(pluginIDs))
	if len(pluginIDs) == 0 {
		return out
	}
	var vals []string
	if managers.Redis != nil {
		keys := make([]string, len(pluginIDs))
		for i, id := range pluginIDs {
			keys[i] = pluginHealthKey(id)
		}
		vals, _ = managers.Redis.MGet(context.Background(), keys...)
	}
	for i, id := range pluginIDs {
		var h pluginHealth
		if i < len(vals) && vals[i] != "" {
			h = parsePluginHealth(vals[i])
		}
		out[id] = PluginReachability{
			Reachable:  h.ConsecutiveFailures < reachableFailureThreshold,
			LastOkUnix: h.LastOkUnix,
		}
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// RunState — operational lifecycle of a Lua plugin, driven from the admin
// dashboard: a plugin is idle until its required settings are filled and it is
// explicitly started. Only a `running` plugin schedules cron tasks, serves
// entrypoints, or appears in ListPlugins.
// ─────────────────────────────────────────────────────────────────────────────

const (
	RunStateWaiting = "waiting" // one or more required settings unset
	RunStateStopped = "stopped" // manually stopped, or never started
	RunStateRunning = "running"
)

func pluginDisabledKey(pluginID string) string { return "plugin_" + pluginID + "_disabled" }

// MissingRequiredSettings returns the ids of this plugin's manifest settings
// marked `required: true` that currently have no stored value.
func (m *LuaPluginManager) MissingRequiredSettings(pluginID string) []string {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	var missing []string
	for _, f := range p.Manifest.Settings.Global {
		if !f.Required {
			continue
		}
		if managers.Settings.GetString("lua:"+pluginID+":global:"+f.ID, "") == "" {
			missing = append(missing, f.ID)
		}
	}
	return missing
}

// hasRequiredSettings reports whether the manifest declares any required field.
func (m *LuaPluginManager) hasRequiredSettings(pluginID string) bool {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	for _, f := range p.Manifest.Settings.Global {
		if f.Required {
			return true
		}
	}
	return false
}

// RunStateOf computes the lifecycle state: waiting > stopped > running. A
// plugin with required settings that was never started counts as stopped.
func (m *LuaPluginManager) RunStateOf(pluginID string) string {
	if len(m.MissingRequiredSettings(pluginID)) > 0 {
		return RunStateWaiting
	}
	switch managers.Settings.GetString(pluginDisabledKey(pluginID), "") {
	case "true":
		return RunStateStopped
	case "false":
		return RunStateRunning
	default: // never set
		if m.hasRequiredSettings(pluginID) {
			return RunStateStopped
		}
		return RunStateRunning
	}
}

// IsOperational reports whether the plugin should schedule tasks, serve
// entrypoints and appear in ListPlugins.
func (m *LuaPluginManager) IsOperational(pluginID string) bool {
	return m.RunStateOf(pluginID) == RunStateRunning
}

// SetRunEnabled flips the stored start/stop flag; schedulers and entrypoint
// gates re-check IsOperational on every call.
func (m *LuaPluginManager) SetRunEnabled(pluginID string, enabled bool) {
	_ = managers.Settings.Save(map[string]any{
		pluginDisabledKey(pluginID): map[bool]string{true: "false", false: "true"}[enabled],
	})
}

// liveRefreshCooldown is the minimum gap between two manual live refreshes
// of one plugin; liveRefreshLast holds the last one (pluginID -> time).
const liveRefreshCooldown = 60 * time.Second

var liveRefreshLast sync.Map

// TriggerLiveRefresh runs pluginID's live_refresh task(s) now, in the
// background, gated by bgTaskSem.
func (m *LuaPluginManager) TriggerLiveRefresh(pluginID string) (ok bool, message string) {
	m.mu.RLock()
	p, found := m.plugins[pluginID]
	m.mu.RUnlock()
	if !found {
		return false, "plugin non caricato"
	}
	if !m.IsOperational(pluginID) {
		return false, "plugin non attivo"
	}

	var tasks []LuaManifestTask
	for _, t := range p.Manifest.Tasks {
		if t.LiveRefresh {
			tasks = append(tasks, t)
		}
	}
	if len(tasks) == 0 {
		return false, "il plugin non supporta l'aggiornamento manuale"
	}
	// Any paired client can ask: one run per plugin per liveRefreshCooldown.
	now := time.Now()
	if v, ok := liveRefreshLast.Load(pluginID); ok && now.Sub(v.(time.Time)) < liveRefreshCooldown {
		return false, "aggiornamento già richiesto da poco, riprova tra un minuto"
	}

	if !TryAcquireBgTaskSem() {
		return false, "un altro task è già in corso, riprova tra poco"
	}
	// Skip rather than wait when a task of this plugin is already running.
	if !p.gate.mu.TryLock() {
		ReleaseBgTaskSem()
		return false, "un task di questo plugin è già in corso, riprova tra poco"
	}

	liveRefreshLast.Store(pluginID, now)

	go func() {
		defer ReleaseBgTaskSem()
		defer p.gate.mu.Unlock()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[lua] live refresh %s: PANIC recuperato: %v", pluginID, r)
			}
		}()
		for _, t := range tasks {
			_, err := m.CallEntrypoint(pluginID, t.Function, nil, "")
			m.RecordTaskResult(pluginID, err == nil)
			if err != nil {
				log.Printf("[lua] live refresh %s/%s: %v", pluginID, t.Function, err)
			} else {
				log.Printf("[lua] live refresh %s/%s: OK", pluginID, t.Function)
				MarkTaskRan(pluginID, t.Function)
			}
		}
	}()
	return true, "aggiornamento avviato"
}

// ─────────────────────────────────────────────────────────────────────────────
// LuaPlugin — single loaded plugin
// ─────────────────────────────────────────────────────────────────────────────

// pluginTaskGate keeps a plugin's tasks from stacking: mu serializes them and
// queued remembers the functions with a run already running or waiting for mu.
// One per plugin id, kept by the manager across reloads — a reload builds a new
// *LuaPlugin, and the run started by the previous one must still block a second
// execution of the same task (see LuaPluginManager.taskGates).
type pluginTaskGate struct {
	mu     sync.Mutex
	queued sync.Map
}

type LuaPlugin struct {
	Manifest LuaManifest
	Dir      string
	Pool     *LuaPool
	LogBuf   *managers.PluginLogBuffer

	stopHR   chan struct{}
	cronStop chan struct{}
	// gate is the plugin id's task lock and queued set, owned by the manager
	// and shared by every instance loaded for that id (see LuaPluginManager).
	gate *pluginTaskGate
	// backoff pauses scheduled tasks that keep failing (task_backoff.go).
	backoff taskBackoff

	// discardedStates counts entrypoint calls whose Lua state was discarded
	// after a timeout (see callWithTimeout); exposed to the dashboard.
	discardedStates atomic.Uint64
}

// discardWarnEvery: log a warning every this-many discards of a plugin.
const discardWarnEvery = 5

// recordDiscard increments discardedStates and periodically logs a warning.
// It never disables the plugin: that decision is left to the operator.
func (p *LuaPlugin) recordDiscard() {
	n := p.discardedStates.Add(1)
	if n%discardWarnEvery == 0 {
		log.Printf("[lua] plugin %s: %d stati Lua scartati per timeout finora — possibile entrypoint/task bloccato, verificare i log del plugin", p.Manifest.ID, n)
	}
}

// IconPath returns the absolute path of the plugin's `icon:` (relative to
// its directory); ok is false when unset, missing, or outside the directory.
func (m *LuaPluginManager) IconPath(pluginID string) (string, bool) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok || p.Manifest.Icon == "" {
		return "", false
	}
	clean := filepath.Clean(p.Manifest.Icon)
	if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	full := filepath.Join(p.Dir, clean)
	// Defense in depth: the resolved path must still sit under the plugin dir.
	if rel, err := filepath.Rel(p.Dir, full); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	fi, err := os.Stat(full)
	if err != nil || fi.IsDir() || !resolvesInside(p.Dir, full) {
		return "", false
	}
	return full, true
}

// resolvesInside reports whether full, with symlinks resolved, stays inside
// dir: for a file that doesn't exist yet, its parent directory must. A
// symlink in a plugin directory must not reach another plugin's files or
// the server's.
func resolvesInside(dir, full string) bool {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	return resolvesInsideRoot(root, full)
}

// resolvesInsideRoot is resolvesInside for a directory whose symlinks are
// already resolved. EvalSymlinks walks the path one component at a time, so a
// caller that checks paths in the same directory over and over pays that walk
// again for nothing: it resolves the directory once and reuses it here (see
// buildStorageModule).
func resolvesInsideRoot(root, full string) bool {
	resolved, err := filepath.EvalSymlinks(full)
	if os.IsNotExist(err) {
		// Not created yet (a file, or a sub-directory write_json will make):
		// judge by the nearest ancestor that exists. full is clean, so the
		// missing tail holds no "..".
		parent := filepath.Dir(full)
		for {
			r, perr := filepath.EvalSymlinks(parent)
			if perr == nil {
				resolved = r
				break
			}
			if !os.IsNotExist(perr) || filepath.Dir(parent) == parent {
				return false
			}
			parent = filepath.Dir(parent)
		}
	} else if err != nil {
		return false
	}
	return resolved == root || strings.HasPrefix(resolved, root+string(filepath.Separator))
}

// ─────────────────────────────────────────────────────────────────────────────
// LuaPluginManager
// ─────────────────────────────────────────────────────────────────────────────

var LuaPlugins = &LuaPluginManager{
	plugins: make(map[string]*LuaPlugin),
}

type LuaPluginManager struct {
	plugins      map[string]*LuaPlugin
	mu           sync.RWMutex
	pluginsRoot  string
	directClient *http.Client // uTLS, no proxy — always used for catalog/API calls

	// proxyMu guards proxyAddr/proxyClient, swapped at runtime from the
	// dashboard (SetProxyAddr) while states are being built.
	proxyMu     sync.RWMutex
	proxyAddr   string
	proxyClient *http.Client // VPN/proxy — the default egress; skipped for direct_egress plugins

	// proxyClients caches one plugin HTTP client per egress proxy URL.
	proxyClients   map[string]*http.Client
	proxyClientsMu sync.Mutex

	// readCo merges identical concurrent read calls, see lua_readcoalesce.go.
	readCo readCoalescer

	// taskGates holds one pluginTaskGate per plugin id (pluginID →
	// *pluginTaskGate). Keyed by id instead of living on the instance: loadPlugin
	// replaces m.plugins[id] with a new instance, and the anti-stacking state of
	// a task still running on the old one must survive that. Never dropped, not
	// even on unload: an update unloads before loading, and a gate reset there
	// would stack the new version's run on the one still going.
	taskGates sync.Map
}

// ProxyClientFor returns a cached http.Client bound to proxyURL (nil when
// proxyURL is empty).
func (m *LuaPluginManager) ProxyClientFor(proxyURL string) *http.Client {
	if proxyURL == "" {
		return nil
	}
	m.proxyClientsMu.Lock()
	defer m.proxyClientsMu.Unlock()
	if m.proxyClients == nil {
		m.proxyClients = map[string]*http.Client{}
	}
	if c := m.proxyClients[proxyURL]; c != nil {
		return c
	}
	c := NewPluginHTTPClient(proxyURL)
	m.proxyClients[proxyURL] = c
	return c
}

func (m *LuaPluginManager) SetProxyAddr(addr string) {
	var c *http.Client
	if addr != "" {
		c = NewPluginHTTPClient(addr)
	}
	m.proxyMu.Lock()
	m.proxyAddr, m.proxyClient = addr, c
	m.proxyMu.Unlock()

	// Reload all active pools so existing VMs pick up the new proxy client.
	// Outside m.mu: a reload runs every plugin's init.lua.
	m.mu.RLock()
	pools := make(map[string]*LuaPool, len(m.plugins))
	for id, p := range m.plugins {
		pools[id] = p.Pool
	}
	m.mu.RUnlock()
	for id, pool := range pools {
		if err := pool.Reload(); err != nil {
			log.Printf("[lua] SetProxyAddr: reload %s failed: %v", id, err)
		}
	}
}

// proxy returns the default VPN proxy address and its client.
func (m *LuaPluginManager) proxy() (string, *http.Client) {
	m.proxyMu.RLock()
	defer m.proxyMu.RUnlock()
	return m.proxyAddr, m.proxyClient
}

func (m *LuaPluginManager) GetProxyAddr() string {
	addr, _ := m.proxy()
	return addr
}

func (m *LuaPluginManager) LoadAll(dir string) error {
	m.pluginsRoot = dir
	if m.directClient == nil {
		m.directClient = NewPluginHTTPClient("")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		// Skip "shared" (modules preloaded into every plugin) and dot-dirs
		// (leftover upload staging directories).
		if !e.IsDir() || e.Name() == "shared" || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if err := m.loadPlugin(filepath.Join(dir, e.Name())); err != nil {
			log.Printf("[lua] plugin %s failed to load: %v", e.Name(), err)
		}
	}
	log.Printf("[lua] plugins loaded: %d", m.count())
	return nil
}

// maxPoolSize caps a manifest's pool_size: every state is created at load
// time, so an absurd value could stall startup or exhaust memory.
const maxPoolSize = 16

func (m *LuaPluginManager) loadPlugin(dir string) error {
	mf, err := readLuaManifest(dir)
	if err != nil {
		return err
	}
	if mf.ID == "" {
		return fmt.Errorf("manifest.yaml missing 'id' in %s", dir)
	}
	if err := CheckMinCore(mf); err != nil {
		return err
	}
	if _, pc := m.proxy(); !mf.DirectEgress && pc == nil {
		log.Printf("[lua] plugin %s routes through the VPN by default but no VPN proxy is configured — its network calls will fail closed until one is set (or add direct_egress: true to its manifest)", mf.ID)
	}
	if mf.VPNOptional && !mf.DirectEgress {
		log.Printf("[lua] plugin %s sets vpn_optional without direct_egress — ignored, the VPN already covers every call", mf.ID)
	}
	scriptPath := filepath.Join(dir, "init.lua")
	if _, err := os.Stat(scriptPath); err != nil {
		return fmt.Errorf("init.lua not found in %s", dir)
	}

	logBuf := managers.NewPluginLogBuffer(mf.ID, 300)

	poolSize := mf.PoolSize
	if poolSize <= 0 {
		poolSize = 2
	}
	if poolSize > maxPoolSize {
		log.Printf("[lua] plugin %s: pool_size %d exceeds the max (%d), clamped", mf.ID, poolSize, maxPoolSize)
		poolSize = maxPoolSize
	}
	var sharedDirs []string
	if m.pluginsRoot != "" {
		sd := filepath.Join(m.pluginsRoot, "shared")
		if info, err := os.Stat(sd); err == nil && info.IsDir() {
			sharedDirs = []string{sd}
		}
	}
	pool, err := NewLuaPool(poolSize, scriptPath, sharedDirs, func(L *lua.LState) {
		direct := m.directClient
		if direct == nil {
			direct = http.DefaultClient
		}
		proxyAddr, proxyClient := m.proxy()
		RegisterSDK(L, SDKOpts{
			PluginID:        mf.ID,
			PluginDir:       dir,
			Redis:           managers.Redis,
			LogBuf:          logBuf,
			HTTPClient:      direct,
			ProxyHTTPClient: proxyClient,
			ProxyURL:        proxyAddr,
			ProxyClientFor:  m.ProxyClientFor,
		}, scopeOf(L))
	})
	if err != nil {
		logBuf.Close()
		return fmt.Errorf("lua pool for %s: %w", mf.ID, err)
	}

	gate, _ := m.taskGates.LoadOrStore(mf.ID, &pluginTaskGate{})
	p := &LuaPlugin{
		Manifest: mf,
		Dir:      dir,
		Pool:     pool,
		LogBuf:   logBuf,
		stopHR:   make(chan struct{}),
		cronStop: make(chan struct{}),
		gate:     gate.(*pluginTaskGate),
	}

	m.mu.Lock()
	if old, ok := m.plugins[mf.ID]; ok && old.Dir != dir {
		// A plugin loaded from another directory may not claim an already-loaded
		// id (it would take over its cache, secrets and settings); reloading from
		// the same directory is allowed.
		m.mu.Unlock()
		pool.Close()
		logBuf.Close()
		return fmt.Errorf("plugin id %q già in uso da un'altra directory (%s)", mf.ID, old.Dir)
	}
	old, replaced := m.plugins[mf.ID]
	if replaced {
		close(old.stopHR)
		close(old.cronStop)
		old.Pool.Close()
		old.LogBuf.Close()
	}
	m.plugins[mf.ID] = p
	m.mu.Unlock()
	if replaced {
		// The replacement may index differently: drop what the old code built
		// so it is not served to the new one (as the pool-only hot reload does).
		// Rate limiters stay: the new code may have just set them at load,
		// and set() reconfigures an existing bucket keeping a 429 pause.
		pluginIndexes.dropPlugin(mf.ID)
	}

	// Before anything reads the catalog cache: pages a previous version built
	// must not be served (fresh or stale) by this one.
	dropCatalogCacheOnVersionChange(mf.ID, mf.Version)

	core.SafeGo("lua/watch-hot-reload:"+mf.ID, func() { m.watchHotReload(p) })
	// Background work (tasks due now, catalog counts) waits loadQuietPeriod:
	// a plugin just installed or updated is usually opened right away, and
	// its first home must not queue behind syncs and counts on a cold cache.
	core.SafeGo("lua/run-tasks:"+mf.ID, func() {
		if waitLoadQuiet(p) {
			m.runTasks(p)
		}
	})
	forgetWarmup(mf.ID)
	scheduleWarmup(mf.ID, func() {
		if waitLoadQuiet(p) {
			m.warmupCatalogCounts(p)
		}
	})
	log.Printf("[lua] plugin %q loaded (v%s)", mf.ID, mf.Version)
	return nil
}

// loadQuietPeriod: see LoadPlugin. A var for tests.
var loadQuietPeriod = 20 * time.Second

// waitLoadQuiet sleeps loadQuietPeriod; false when p was unloaded meanwhile.
func waitLoadQuiet(p *LuaPlugin) bool {
	if loadQuietPeriod <= 0 {
		return true
	}
	select {
	case <-time.After(loadQuietPeriod):
		return true
	case <-p.cronStop:
		return false
	}
}

// catalogVersionKey remembers the plugin version whose pages fill the catalog
// cache (managers.CatalogCacheKey, keyed without a version).
func catalogVersionKey(pluginID string) string {
	return "mycelium:plugin:" + pluginID + ":catalog_version"
}

// dropCatalogCacheOnVersionChange deletes a plugin's cached catalog pages and
// item counts when the loaded version differs from the one that built them
// (an update, or the first boot after one). The catalog cache keeps a stale
// copy for hours (pileus/catalog_swr.go): without this an updated plugin kept
// showing the old version's carousels — new rows, changed sorting or
// filtering — until every page had been refreshed. A plain restart or a
// reload of the same version keeps the cache, which is what lets the home
// show up at once while plugins warm up.
func dropCatalogCacheOnVersionChange(pluginID, version string) {
	if managers.Redis == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	key := catalogVersionKey(pluginID)
	prev, found, err := managers.Redis.GetFound(ctx, key)
	if err != nil || (found && prev == version) {
		return
	}
	n, derr := managers.Redis.DelByPattern(ctx, "mycelium:plugin:"+pluginID+":catalog:*")
	if derr != nil {
		log.Printf("[lua] plugin %s: svuotamento cache cataloghi fallito: %v", pluginID, derr)
		return // il marker resta vecchio: si riprova al prossimo caricamento
	}
	n2, _ := managers.Redis.DelByPattern(ctx, "mycelium:plugin:"+pluginID+":catalog_count:*")
	if found {
		log.Printf("[lua] plugin %s: versione %s → %s, svuotate %d pagine di catalogo in cache (%d conteggi)", pluginID, prev, version, n, n2)
	}
	_ = managers.Redis.Set(ctx, key, version, 0)
}

// taskLastRunKey returns the Redis key used to persist the last-run timestamp of a task.
func taskLastRunKey(pluginID, fn string) string {
	return "mycelium:task:lastrun:" + pluginID + ":" + fn
}

// MarkTaskRan records that a task just ran — cron or manual — so the startup
// catch-up (taskDue) doesn't treat it as overdue on the next restart.
func MarkTaskRan(pluginID, fn string) {
	if managers.Redis == nil {
		return
	}
	// A run the plugin itself marked as failed (set_plugin_status("error", …))
	// doesn't count as a recent run, so it is retried on the next tick.
	if LuaPlugins != nil && LuaPlugins.GetStatus(pluginID).Label == StatusError {
		log.Printf("[lua] task %s/%s: stato plugin = error, marker last-run NON scritto (riproverà al prossimo avvio)", pluginID, fn)
		return
	}
	_ = managers.Redis.Set(context.Background(), taskLastRunKey(pluginID, fn), fmt.Sprintf("%d", time.Now().Unix()), 0)
}

// cronInterval parses "@every <duration>" and returns the duration, or 0 if unparseable.
func cronInterval(spec string) time.Duration {
	var d time.Duration
	if _, err := fmt.Sscanf(spec, "@every %s", new(string)); err == nil {
		var s string
		fmt.Sscanf(spec, "@every %s", &s)
		if parsed, err := time.ParseDuration(s); err == nil {
			d = parsed
		}
	}
	return d
}

// runTasks schedules the manifest's cron tasks.
// bgTaskSem caps concurrent background tasks process-wide, so tasks that are
// all due at once (e.g. at boot) don't run every heavy catalog sync in
// parallel. Capacity 2 lets a light task run beside one long sync; 1 on a
// low-end machine (core.LowEnd), so the background never takes two of its
// slow cores from the clients.
var bgTaskSem = make(chan struct{}, bgTaskSlots())

func bgTaskSlots() int {
	if core.LowEnd() {
		return 1
	}
	return 2
}

// TryAcquireBgTaskSem takes a bgTaskSem slot without blocking (the
// dashboard's manual run answers busy/started at once). On true the caller
// must ReleaseBgTaskSem() when done (defer).
func TryAcquireBgTaskSem() bool {
	select {
	case bgTaskSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// ReleaseBgTaskSem releases a slot taken with TryAcquireBgTaskSem.
func ReleaseBgTaskSem() {
	<-bgTaskSem
}

// TryAcquirePluginTaskLock takes pluginID's task lock without blocking, so a
// manual run never overlaps a scheduled run of the same plugin. Returns a
// release function and true when acquired; call release only when ok.
func (m *LuaPluginManager) TryAcquirePluginTaskLock(pluginID string) (release func(), ok bool) {
	m.mu.RLock()
	p, found := m.plugins[pluginID]
	m.mu.RUnlock()
	if !found {
		return nil, false
	}
	if !p.gate.mu.TryLock() {
		return nil, false
	}
	return p.gate.mu.Unlock, true
}

// taskDue reports whether t should run now: never run before, or its
// "@every" interval has elapsed. A task with a calendar cron expression is
// due only if it never ran (afterwards the scheduler runs it on time); one
// with cron "" is manual-only and never due.
func (m *LuaPluginManager) taskDue(ctx context.Context, pluginID string, t LuaManifestTask) bool {
	if t.Cron == "" {
		return false
	}
	if managers.Redis == nil {
		return true
	}
	val, err := managers.Redis.Get(ctx, taskLastRunKey(pluginID, t.Function))
	if err != nil || val == "" {
		return true
	}
	interval := cronInterval(t.Cron)
	if interval <= 0 {
		return false
	}
	var lastRun int64
	if _, err := fmt.Sscanf(val, "%d", &lastRun); err != nil {
		return true
	}
	return time.Since(time.Unix(lastRun, 0)) >= interval
}

// runTaskNow executes t, re-checking that the plugin is running (callers may
// race a stop or a settings change). A run of t already running or queued
// makes this one a no-op. The plugin's task lock is taken before the global
// bgTaskSem slot: waiting for this plugin's other task must not hold one of
// the process-wide slots.
func (m *LuaPluginManager) runTaskNow(p *LuaPlugin, t LuaManifestTask) {
	if !m.IsOperational(p.Manifest.ID) {
		log.Printf("[lua] task %s/%s: skip (plugin non attivo: %s)", p.Manifest.ID, t.Function, m.RunStateOf(p.Manifest.ID))
		return
	}
	if wait := p.backoff.paused(t.Function); wait > 0 {
		return // logged when the pause started
	}
	if _, busy := p.gate.queued.LoadOrStore(t.Function, true); busy {
		log.Printf("[lua] task %s/%s: skip (esecuzione precedente ancora in corso)", p.Manifest.ID, t.Function)
		return
	}
	defer p.gate.queued.Delete(t.Function)
	p.gate.mu.Lock()
	defer p.gate.mu.Unlock()
	bgTaskSem <- struct{}{}
	defer func() { <-bgTaskSem }()
	// Both waits above can take minutes: re-check the gate now that they are
	// over, or an admin «Ferma» pressed while this task queued still runs.
	if !m.IsOperational(p.Manifest.ID) {
		log.Printf("[lua] task %s/%s: skip (plugin non attivo dopo la coda: %s)", p.Manifest.ID, t.Function, m.RunStateOf(p.Manifest.ID))
		return
	}
	// Recover here: this runs in its own goroutine, and an unrecovered panic
	// would crash the process with bgTaskSem/taskMu still held.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[lua] task %s/%s: PANIC recuperato: %v", p.Manifest.ID, t.Function, r)
		}
	}()
	_, err := m.CallEntrypoint(p.Manifest.ID, t.Function, nil, "")
	m.RecordTaskResult(p.Manifest.ID, err == nil)
	if pause := p.backoff.record(t.Function, err == nil); pause > 0 {
		log.Printf("[lua] task %s/%s: fallito più volte di fila, le prossime esecuzioni programmate sono sospese per %s", p.Manifest.ID, t.Function, pause)
	}
	if err != nil {
		log.Printf("[lua] task %s/%s: %v", p.Manifest.ID, t.Function, err)
	} else {
		log.Printf("[lua] task %s/%s: OK", p.Manifest.ID, t.Function)
		MarkTaskRan(p.Manifest.ID, t.Function)
	}
	// After any task, refresh auto_hide_when_empty catalog counts (at most
	// once per warmupMinGap, see warmup_debounce.go).
	scheduleWarmup(p.Manifest.ID, func() { m.warmupCatalogCounts(p) })
}

// RunDueTasksNow runs pluginID's due cron tasks right away — called when a
// plugin is started from the dashboard, since runTasks' initial pass only
// happens at load time.
func (m *LuaPluginManager) RunDueTasksNow(pluginID string) {
	m.mu.RLock()
	p, found := m.plugins[pluginID]
	m.mu.RUnlock()
	if !found || !m.IsOperational(pluginID) {
		return
	}
	ctx := context.Background()
	for _, task := range p.Manifest.Tasks {
		t := task
		if m.taskDue(ctx, pluginID, t) {
			go m.runTaskNow(p, t)
		}
	}
}

func (m *LuaPluginManager) runTasks(p *LuaPlugin) {
	if len(p.Manifest.Tasks) == 0 {
		return
	}

	ctx := context.Background()

	for _, task := range p.Manifest.Tasks {
		t := task
		if m.taskDue(ctx, p.Manifest.ID, t) {
			go m.runTaskNow(p, t)
		} else if t.Cron == "" {
			log.Printf("[lua] task %s/%s: manual-only (cron vuoto), disponibile in dashboard", p.Manifest.ID, t.Function)
		} else {
			log.Printf("[lua] task %s/%s: skip (eseguito di recente)", p.Manifest.ID, t.Function)
		}
	}

	c := cron.New()
	for _, task := range p.Manifest.Tasks {
		if task.Cron == "" {
			continue // manual-only: never scheduled
		}
		t := task
		_, err := c.AddFunc(t.Cron, func() { m.runTaskNow(p, t) })
		if err != nil {
			log.Printf("[lua] plugin %s: invalid cron %q for task %s: %v", p.Manifest.ID, t.Cron, t.Function, err)
		}
	}
	c.Start()
	<-p.cronStop
	stopCtx := c.Stop()
	<-stopCtx.Done()
}

// resolveCatalogDefs returns the effective catalog list for p.
// If the plugin declares a "catalog_list" entrypoint the result of that call
// is used (allows fully dynamic catalogs). Falls back to the static manifest
// list on error or if the entrypoint is absent.
func (m *LuaPluginManager) resolveCatalogDefs(p *LuaPlugin) []LuaCatalogDef {
	if _, ok := p.Manifest.Entrypoints[EPGetCatalogList]; !ok {
		return p.Manifest.Exposes.Catalogs
	}
	// A stopped plugin must not run Lua: ListPlugins resolves catalog defs of
	// every loaded plugin before filtering.
	if !m.IsOperational(p.Manifest.ID) {
		return p.Manifest.Exposes.Catalogs
	}
	if defs, ok := m.callCatalogList(p); ok {
		return defs
	}
	return p.Manifest.Exposes.Catalogs
}

// callCatalogList runs the plugin's catalog_list; ok=false when it failed.
func (m *LuaPluginManager) callCatalogList(p *LuaPlugin) ([]LuaCatalogDef, bool) {
	raw, err := m.CallEntrypointJSON(p.Manifest.ID, EPGetCatalogList, nil, "")
	if err != nil {
		log.Printf("[lua] catalog_list %s: %v (using manifest)", p.Manifest.ID, err)
		return nil, false
	}
	var defs []LuaCatalogDef
	if err := json.Unmarshal(raw, &defs); err != nil {
		log.Printf("[lua] catalog_list %s: parse: %v (using manifest)", p.Manifest.ID, err)
		return nil, false
	}
	return defs, true
}

// ResolveCatalogDefs is the catalog list for ListPlugins: like
// resolveCatalogDefs, but it never waits on a busy Lua pool for more than a
// moment — the last known list instead (catalog_defs_cache.go).
func (m *LuaPluginManager) ResolveCatalogDefs(pluginID string) []LuaCatalogDef {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	if _, has := p.Manifest.Entrypoints[EPGetCatalogList]; !has || !m.IsOperational(pluginID) {
		return p.Manifest.Exposes.Catalogs
	}
	return catalogDefs.get(pluginID, p.Manifest.Version,
		func() ([]LuaCatalogDef, bool) { return m.callCatalogList(p) },
		p.Manifest.Exposes.Catalogs)
}

// OnCatalogWarmed, when set, gets page 1 of every catalog the counts below
// fetch (raw get_catalog result): the image proxy prewarms the covers the
// home will ask for (api/image_prewarm.go). Must not block.
var OnCatalogWarmed func(pluginID, catalogID string, raw []byte)

// warmupCatalogCounts fetches page 1 for every auto_hide_when_empty catalog
// and writes the item count to Redis. Called in a goroutine after each task
// run so that ListPlugins reflects current catalog state without waiting for
// a user to open each carousel first.
func (m *LuaPluginManager) warmupCatalogCounts(p *LuaPlugin) {
	if managers.Redis == nil {
		return
	}
	// Only running plugins; this takes a bgTaskSem slot like a real task.
	if !m.IsOperational(p.Manifest.ID) {
		return
	}
	bgTaskSem <- struct{}{}
	defer func() { <-bgTaskSem }()
	// Runs in its own goroutine: recover so a panic can't crash the process.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[lua] warmupCatalogCounts %s: PANIC recuperato: %v", p.Manifest.ID, r)
		}
	}()
	for _, c := range m.resolveCatalogDefs(p) {
		if !c.AutoHideWhenEmpty {
			continue
		}
		cat := c
		raw, err := m.CallEntrypointJSONBackground(p.Manifest.ID, EPGetCatalog, map[string]any{
			"catalog_id": cat.ID,
			"page":       1,
		}, "")
		if err != nil {
			// A failed call is "unknown", not "empty": keep the cached count instead of
			// hiding the catalog.
			log.Printf("[lua] warmup count %s/%s: skip (%v)", p.Manifest.ID, cat.ID, err)
			continue
		}

		if hook := OnCatalogWarmed; hook != nil && len(raw) > 0 {
			hook(p.Manifest.ID, cat.ID, raw)
		}

		count := 0
		if len(raw) > 0 {
			// Support both plain array and {items:[...], has_more:bool} shape.
			var wrapper struct {
				Items []json.RawMessage `json:"items"`
			}
			if jerr := json.Unmarshal(raw, &wrapper); jerr == nil && wrapper.Items != nil {
				count = len(wrapper.Items)
			} else {
				var arr []json.RawMessage
				if jerr2 := json.Unmarshal(raw, &arr); jerr2 == nil {
					count = len(arr)
				}
			}
		}

		// TTL outlives the usual refresh intervals of live catalogs.
		wCtx, wCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = managers.Redis.Set(wCtx, managers.CatalogCountKey(p.Manifest.ID, cat.ID),
			strconv.Itoa(count), 30*time.Minute)
		wCancel()
		log.Printf("[lua] warmup count %s/%s: %d items", p.Manifest.ID, cat.ID, count)
	}
}

// defaultEntrypointTimeout is the budget of a plugin call when the manifest
// sets no timeout_seconds for it. It is also the budget of every entrypoint
// that isn't a task (resolve chains several network calls).
const defaultEntrypointTimeout = 90 * time.Second

// entrypointTimeout is the ctx budget for calling ep (alias-resolved to
// fnName): the task's timeout_seconds when set (max 15 min), else the default.
func entrypointTimeout(mf LuaManifest, ep, fnName string) time.Duration {
	for _, t := range mf.Tasks {
		if t.TimeoutSec <= 0 {
			continue
		}
		if t.Function == fnName || t.Function == ep {
			d := time.Duration(t.TimeoutSec) * time.Second
			if d > 15*time.Minute {
				d = 15 * time.Minute
			}
			return d
		}
	}
	if isReadEntrypoint(ep) {
		return readEntrypointTimeout
	}
	return defaultEntrypointTimeout
}

// readEntrypointTimeout bounds the plain read entrypoints (search, filters,
// details, browse, streams): shorter than resolve's budget so a stuck
// upstream frees its LState sooner. The client's read timeout sits just above.
const readEntrypointTimeout = 45 * time.Second

func isReadEntrypoint(ep string) bool {
	switch ep {
	case EPSearch, EPGetSearchFilters, EPGetDetails, EPBrowse, EPGetStreams, EPCalendar:
		return true
	}
	return false
}

// callWithTimeout runs L.CallByParam bounded by ctx. On timeout the goroutine
// keeps running (Go can't kill it), so the caller must discard L instead of
// returning it to the pool (see LuaPool.DiscardAndReplace).
func callWithTimeout(ctx context.Context, L *lua.LState, fn lua.LValue, args *lua.LTable) (callErr error, timedOut bool) {
	// With a context bound, gopher-lua stops the abandoned goroutine at the next
	// instruction once ctx is done. Cleared only on normal completion; a
	// timed-out L is discarded.
	L.SetContext(ctx)
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("panic: %v", r)
			}
		}()
		done <- L.CallByParam(lua.P{Fn: fn, NRet: 2, Protect: true}, args)
	}()
	select {
	case err := <-done:
		L.RemoveContext()
		return err, false
	case <-ctx.Done():
		return ctx.Err(), true
	}
}

// userAcquireWait caps how long a user-facing call waits for a free LState;
// a pool full for this long means an overloaded plugin. A var for tests.
var userAcquireWait = 15 * time.Second

// A finished plugin call is logged only when it waited for a state or ran
// long.
const (
	slowWaitLog = time.Second
	slowExecLog = 3 * time.Second
)

// callClass says who is waiting on a plugin call, which decides how it may
// use the plugin's small LState pool.
type callClass int

const (
	// classInteractive: a user just asked for this (details, browse, search,
	// streams, resolve). Never held back by a slot, but waits a bounded time.
	classInteractive callClass = iota
	// classCatalog: the GetCatalog entrypoint. Shares one budget with
	// classBackground (LuaPool.BackgroundSlot/CatalogSlot), so an interactive
	// call always finds a free state.
	classCatalog
	// classBackground: cron tasks and the catalog-count warmup. Shares the
	// same budget as classCatalog above.
	classBackground
)

func (c callClass) String() string {
	switch c {
	case classCatalog:
		return "catalog"
	case classBackground:
		return "background"
	}
	return "interactive"
}

// classOf is the class of a request-driven call to entrypoint ep.
func classOf(ep string) callClass {
	if ep == EPGetCatalog || ep == EPGetCatalogList {
		return classCatalog
	}
	return classInteractive
}

// acquireForCall borrows an LState for one plugin call. Catalog and
// background callers first take their slot so they can never hold every
// state; interactive callers wait a bounded time. done must always be called
// (defer) — it gives the slot back; release returns the LState itself and is
// only for the normal, non-timeout path.
func acquireForCall(ctx context.Context, p *LuaPlugin, class callClass) (L *lua.LState, release, done func(), wait time.Duration, err error) {
	start := time.Now()
	done = func() {}
	waitCtx := ctx
	switch class {
	case classBackground, classCatalog:
		take := p.Pool.BackgroundSlot
		if class == classCatalog {
			take = p.Pool.CatalogSlot
		}
		free, serr := take(ctx)
		if serr != nil {
			return nil, nil, nil, time.Since(start), serr
		}
		done = free
	default:
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, userAcquireWait)
		defer cancel()
	}
	L, release, err = p.Pool.Acquire(waitCtx)
	wait = time.Since(start)
	if err != nil {
		done()
		if class == classInteractive && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			free, size := p.Pool.Stats()
			err = fmt.Errorf("%w: nessuno stato Lua libero entro %s (liberi %d/%d)", ErrPluginBusy, userAcquireWait, free, size)
		}
		return nil, nil, nil, wait, err
	}
	return L, release, done, wait, nil
}

// logCall records how a plugin call went when it is worth a line: it timed
// out, could not get a state, waited for one, or ran long. outcome is "ok",
// "error", "timeout" or "busy".
func (p *LuaPlugin) logCall(fnName string, class callClass, wait, exec time.Duration, outcome string) {
	if outcome != "timeout" && outcome != "busy" && wait < slowWaitLog && exec < slowExecLog {
		return
	}
	free, size := p.Pool.Stats()
	log.Printf("[lua] call plugin=%s fn=%s class=%s outcome=%s wait=%s exec=%s free=%d/%d",
		p.Manifest.ID, fnName, class, outcome,
		wait.Round(time.Millisecond), exec.Round(time.Millisecond), free, size)
}

// CallEntrypoint calls a named entrypoint (by manifest key OR by Lua function
// name directly) as background work: cron tasks and manual runs, capped so
// they can't hold every LState.
func (m *LuaPluginManager) CallEntrypoint(pluginID, ep string, args map[string]any, profileID string) (any, error) {
	var out any
	err := m.runEntrypoint(context.Background(), pluginID, ep, args, profileID, nil, classBackground, 0,
		func(ret lua.LValue) { out = luaToGo(ret) })
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CallEntrypointJSON is like CallEntrypoint but serialises the Lua return
// value straight to JSON.
func (m *LuaPluginManager) CallEntrypointJSON(pluginID, ep string, args map[string]any, profileID string) (json.RawMessage, error) {
	return m.CallEntrypointJSONCtx(context.Background(), pluginID, ep, args, profileID)
}

// CallEntrypointJSONCtx is CallEntrypointJSON bound to the caller's ctx, so
// the call stops when the request goes away. Coalesced reads are the
// exception: one call serves every identical request.
func (m *LuaPluginManager) CallEntrypointJSONCtx(ctx context.Context, pluginID, ep string, args map[string]any, profileID string) (json.RawMessage, error) {
	if coalescibleRead(ep) {
		if key, ok := readKey(pluginID, ep, profileID, args); ok {
			// Not bound to one caller's cancellation (others may be waiting on
			// it), and not from its device either: a plugin orders its sources by
			// what the device plays (client_caps), so only devices alike share a
			// read. The flight is cancelled once its last caller has gone away.
			remote, caps := ClientRemote(ctx), ClientCapsFrom(ctx)
			key += "\x00" + strconv.FormatBool(remote) + "\x00" + caps.String()
			return m.readCo.do(ctx, key, func(flightCtx context.Context) (json.RawMessage, error) {
				dev := WithClientCaps(WithClientRemote(flightCtx, remote), caps)
				return m.callEntrypointJSON(dev, pluginID, ep, args, profileID, nil, false, 0)
			})
		}
	}
	return m.callEntrypointJSON(ctx, pluginID, ep, args, profileID, nil, false, 0)
}

// CallEntrypointJSONBackground is CallEntrypointJSON for work nobody waits
// on: it can't hold every LState, so a user request always finds one free.
func (m *LuaPluginManager) CallEntrypointJSONBackground(pluginID, ep string, args map[string]any, profileID string) (json.RawMessage, error) {
	return m.callEntrypointJSON(context.Background(), pluginID, ep, args, profileID, nil, true, 0)
}

// CallEntrypointJSONBackgroundCtx is CallEntrypointJSONBackground bound to
// ctx, with progress forwarded to onProgress and a cap on the wait for a
// state: past acquireWait (> 0) it gives up with ErrPluginBusy instead of
// queuing behind cron tasks. Used for resolves nobody is waiting on yet
// (WarmStream).
func (m *LuaPluginManager) CallEntrypointJSONBackgroundCtx(ctx context.Context, pluginID, ep string, args map[string]any, profileID string, onProgress ProgressFunc, acquireWait time.Duration) (json.RawMessage, error) {
	return m.callEntrypointJSON(ctx, pluginID, ep, args, profileID, onProgress, true, acquireWait)
}

// CallEntrypointJSONWithProgressCtx is CallEntrypointJSONCtx with
// mycelium.progress(status, message) updates forwarded to onProgress while
// the plugin runs (used by resolve_stream).
func (m *LuaPluginManager) CallEntrypointJSONWithProgressCtx(ctx context.Context, pluginID, ep string, args map[string]any, profileID string, onProgress ProgressFunc) (json.RawMessage, error) {
	return m.callEntrypointJSON(ctx, pluginID, ep, args, profileID, onProgress, false, 0)
}

// callEntrypointJSON runs one entrypoint and serialises its result to JSON.
// acquireWait > 0 caps the wait for a free state (ErrPluginBusy past it); 0
// waits as the class does.
func (m *LuaPluginManager) callEntrypointJSON(parent context.Context, pluginID, ep string, args map[string]any, profileID string, onProgress ProgressFunc, background bool, acquireWait time.Duration) (json.RawMessage, error) {
	class := classOf(ep)
	if background {
		class = classBackground
	}
	var out json.RawMessage
	var tooBig bool
	var resultBytes int
	err := m.runEntrypoint(parent, pluginID, ep, args, profileID, onProgress, class, acquireWait,
		func(ret lua.LValue) {
			if ret == lua.LNil {
				out = json.RawMessage("null")
				return
			}
			g := newLuaConvGuard()
			var buf bytes.Buffer
			luaValueToJSONGuarded(&buf, ret, g)
			resultBytes = buf.Len()
			if g.overJSON() {
				tooBig = true
				return
			}
			out = buf.Bytes()
		})
	if err != nil {
		return nil, err
	}
	if tooBig {
		return nil, fmt.Errorf("plugin %q %s: risultato di %d MiB, il limite è %d MiB",
			pluginID, ep, (resultBytes+(1<<20)-1)/(1<<20), maxLuaResultJSONBytes/(1<<20))
	}
	return out, nil
}

// runEntrypoint is the one path every plugin call takes: borrow a state for
// class, run the function bounded by the entrypoint's timeout, and hand its
// first return value to convert while the state is still held. The Lua
// convention is `return value, err_string`; a non-empty err_string becomes a
// *PluginError.
//
// After a timeout the abandoned goroutine may still run on the state (and
// read its scope), so the state is discarded and replaced instead of being
// returned to the pool.
func (m *LuaPluginManager) runEntrypoint(parent context.Context, pluginID, ep string, args map[string]any, profileID string, onProgress ProgressFunc, class callClass, acquireWait time.Duration, convert func(lua.LValue)) error {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrPluginNotLoaded, pluginID)
	}

	fnName := ep
	if alias, ok := p.Manifest.Entrypoints[ep]; ok {
		fnName = alias
	}

	ctx, cancel := context.WithTimeout(parent, entrypointTimeout(p.Manifest, ep, fnName))
	defer cancel()

	acqCtx := ctx
	if acquireWait > 0 {
		var acqCancel context.CancelFunc
		acqCtx, acqCancel = context.WithTimeout(ctx, acquireWait)
		defer acqCancel()
	}
	L, release, done, wait, err := acquireForCall(acqCtx, p, class)
	if err != nil {
		p.logCall(fnName, class, wait, 0, "busy")
		if acquireWait > 0 && ctx.Err() == nil {
			return fmt.Errorf("plugin %q: %w: nessuno stato Lua libero entro %s", pluginID, ErrPluginBusy, acquireWait)
		}
		return fmt.Errorf("plugin %q: pool acquire: %w", pluginID, err)
	}
	defer done()
	execStart := time.Now()
	outcome := "ok"
	defer func() { p.logCall(fnName, class, wait, time.Since(execStart), outcome) }()

	released := false
	sc := scopeOf(L)
	defer func() {
		if !released {
			// Strip globals the call leaked and reset the per-call scope before the
			// state goes back: its next user can be another profile.
			sc.resetNewGlobals(L)
			sc.reset()
			release()
		}
	}()

	// Per-call state goes into the LState's callScope, read live by the SDK.
	// requireProxy is forced for a video-flow entrypoint of a VPN-optional
	// plugin.
	scReqProxy, scProxyURL := m.pluginCallProxy(pluginID, ep)
	sc.set(ctx, profileID, scReqProxy, scProxyURL, onProgress)

	fn := L.GetGlobal(fnName)
	if fn == lua.LNil {
		return fmt.Errorf("plugin %q: function %q not defined", pluginID, fnName)
	}

	callErr, timedOut := callWithTimeout(ctx, L, fn, mapToLuaTable(L, args))
	if timedOut {
		outcome = "timeout"
		released = true
		p.recordDiscard()
		// Rebuilding the state re-runs init.lua and every module: off the
		// caller's path, which has already waited out the whole timeout.
		core.SafeGo("lua/discard-replace", func() { p.Pool.DiscardAndReplace(L) })
		return fmt.Errorf("plugin %q %s: %w, esecuzione abbandonata", pluginID, fnName, ErrPluginTimeout)
	}
	if callErr != nil {
		outcome = "error"
		return fmt.Errorf("plugin %q %s: %w", pluginID, fnName, callErr)
	}

	errVal := L.Get(-1)
	ret := L.Get(-2)
	L.Pop(2)
	if errStr, ok := errVal.(lua.LString); ok && string(errStr) != "" {
		return &PluginError{PluginID: pluginID, Fn: fnName, Msg: string(errStr)}
	}
	convert(ret)
	return nil
}

// luaValueToJSON serialises a Lua value straight to JSON.
func luaValueToJSON(w *bytes.Buffer, v lua.LValue) {
	luaValueToJSONGuarded(w, v, newLuaConvGuard())
}

func luaValueToJSONGuarded(w *bytes.Buffer, v lua.LValue, g *luaConvGuard) {
	if g.overJSON() {
		return // past the cap: stop appending, the caller reports the refusal
	}
	switch val := v.(type) {
	case *lua.LNilType:
		w.WriteString("null")
	case lua.LBool:
		if bool(val) {
			w.WriteString("true")
		} else {
			w.WriteString("false")
		}
	case lua.LNumber:
		f := float64(val)
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0):
			w.WriteString("null") // JSON has no NaN/Inf: the whole result would be invalid
		case float64(int64(f)) == f:
			w.WriteString(strconv.FormatInt(int64(f), 10))
		default:
			w.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
		}
	case lua.LString:
		writeJSONString(w, string(val))
		g.chargeJSON(w.Len())
	case *lua.LTable:
		if !g.enter(val) {
			w.WriteString("null") // cycle / too deep / too many tables
			return
		}
		luaTableToJSON(w, val, g)
		g.leave(val)
		g.chargeJSON(w.Len())
	default:
		writeJSONString(w, v.String())
		g.chargeJSON(w.Len())
	}
}

// luaTableToJSON decides array vs object using the same heuristic as luaTableToGo.
func luaTableToJSON(w *bytes.Buffer, t *lua.LTable, g *luaConvGuard) {
	isArray := true
	maxIdx := 0
	// One key that is not an index decides the table is an object, so the scan
	// stops there instead of walking the whole table twice.
	for k, _ := t.Next(lua.LNil); k != lua.LNil; k, _ = t.Next(k) {
		n, ok := k.(lua.LNumber)
		if !ok {
			isArray = false
			break
		}
		idx := int(n)
		if float64(idx) != float64(n) || idx < 1 {
			isArray = false
			break
		}
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	if isArray && maxIdx == t.Len() {
		w.WriteByte('[')
		for i := 1; i <= maxIdx; i++ {
			if i > 1 {
				w.WriteByte(',')
			}
			luaValueToJSONGuarded(w, t.RawGetInt(i), g)
		}
		w.WriteByte(']')
		return
	}
	w.WriteByte('{')
	first := true
	// Next hands back the key the table already holds, where ForEach would box
	// a fresh LValue per entry.
	for k, v := t.Next(lua.LNil); k != lua.LNil; k, v = t.Next(k) {
		if !first {
			w.WriteByte(',')
		}
		first = false
		writeJSONString(w, k.String())
		w.WriteByte(':')
		luaValueToJSONGuarded(w, v, g)
	}
	w.WriteByte('}')
}

// jsonHexDigits is the nibble table for the \uXXXX escapes.
const jsonHexDigits = "0123456789abcdef"

// writeJSONString appends s to w as a JSON string with the escaping
// encoding/json applies by default: quote and backslash, the control
// characters, < > & (a plugin title cannot inject markup into a response),
// invalid UTF-8 as U+FFFD and U+2028/U+2029. json.Marshal instead allocates an
// encoder and a growing []byte per string, and a plugin result carries
// thousands of them.
func writeJSONString(w *bytes.Buffer, s string) {
	w.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				i++
				continue
			}
			w.WriteString(s[start:i])
			switch c {
			case '\\', '"':
				w.WriteByte('\\')
				w.WriteByte(c)
			case '\b':
				w.WriteString(`\b`)
			case '\f':
				w.WriteString(`\f`)
			case '\n':
				w.WriteString(`\n`)
			case '\r':
				w.WriteString(`\r`)
			case '\t':
				w.WriteString(`\t`)
			default: // every other byte below 0x20
				w.WriteString(`\u00`)
				w.WriteByte(jsonHexDigits[c>>4])
				w.WriteByte(jsonHexDigits[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// encoding/json replaces an invalid byte with U+FFFD itself.
			w.WriteString(s[start:i])
			w.WriteString("\uFFFD")
			i += size
			start = i
			continue
		}
		// U+2028/U+2029 are legal JSON but not legal JavaScript, so
		// encoding/json escapes them unconditionally.
		if r == '\u2028' || r == '\u2029' {
			w.WriteString(s[start:i])
			w.WriteString(`\u202`)
			w.WriteByte(jsonHexDigits[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	w.WriteString(s[start:])
	w.WriteByte('"')
}

// GetStatusBatch reads the runtime status of several plugins in one MGET;
// statusFallback derives one for a plugin that never set it. The health keys
// ride the same MGET, so the fallback costs no extra GET per plugin.
func (m *LuaPluginManager) GetStatusBatch(pluginIDs []string) map[string]PluginStatus {
	result := make(map[string]PluginStatus, len(pluginIDs))
	if len(pluginIDs) == 0 {
		return result
	}
	var vals []string
	if managers.Redis != nil {
		keys := make([]string, 0, len(pluginIDs)*2)
		for _, id := range pluginIDs {
			keys = append(keys, pluginStatusKey(id))
		}
		for _, id := range pluginIDs {
			keys = append(keys, pluginHealthKey(id))
		}
		vals, _ = managers.Redis.MGet(context.Background(), keys...)
	}
	for i, id := range pluginIDs {
		if i < len(vals) && vals[i] != "" {
			var s PluginStatus
			if json.Unmarshal([]byte(vals[i]), &s) == nil && s.Label != "" {
				result[id] = s
				continue
			}
		}
		// Second half of the MGET: this plugin's health, for the fallback.
		var h pluginHealth
		if hi := len(pluginIDs) + i; hi < len(vals) && vals[hi] != "" {
			h = parsePluginHealth(vals[hi])
		}
		result[id] = m.statusFallback(id, &h)
	}
	return result
}

// GetLogBuffer returns the PluginLogBuffer for pluginID, or nil if not loaded.
func (m *LuaPluginManager) GetLogBuffer(pluginID string) *managers.PluginLogBuffer {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	return p.LogBuf
}

// Has reports whether a Lua plugin with pluginID is loaded.
func (m *LuaPluginManager) Has(pluginID string) bool {
	m.mu.RLock()
	_, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	return ok
}

// EntrypointInfo reports whether pluginID is loaded, whether its manifest
// maps entrypoint ep, and its version (a cache key for what it returns).
func (m *LuaPluginManager) EntrypointInfo(pluginID, ep string) (loaded, declared bool, version string) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return false, false, ""
	}
	_, declared = p.Manifest.Entrypoints[ep]
	return true, declared, p.Manifest.Version
}

// GetMeta returns manifest info for all loaded Lua plugins.
func (m *LuaPluginManager) GetMeta() []LuaManifest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]LuaManifest, 0, len(m.plugins))
	for _, p := range m.plugins {
		out = append(out, p.Manifest)
	}
	return out
}

// LuaPluginMeta combines the manifest with the live runtime status.
type LuaPluginMeta struct {
	LuaManifest
	Status PluginStatus `json:"status"`
	// RunState is the operational lifecycle: "waiting" | "stopped" | "running".
	RunState string `json:"run_state"`
	// MissingRequired lists the ids of required settings still unset (only
	// populated when RunState == "waiting").
	MissingRequired []string `json:"missing_required"`
	// Egress is the network-exit profile of the plugin's video flow
	// (managers.EgressProfiles).
	Egress string `json:"egress"`
	// DiscardedStates counts Lua states discarded after an entrypoint timeout
	// since load; a growing number flags a stuck task or entrypoint.
	DiscardedStates uint64 `json:"discarded_states"`
}

// GetMetaWithStatus returns manifest + current runtime status for all loaded plugins.
func (m *LuaPluginManager) GetMetaWithStatus() []LuaPluginMeta {
	m.mu.RLock()
	ids := make([]string, 0, len(m.plugins))
	manifests := make(map[string]LuaManifest, len(m.plugins))
	for id, p := range m.plugins {
		ids = append(ids, id)
		manifests[id] = p.Manifest
	}
	m.mu.RUnlock()

	// One MGET for every plugin's status (+ health for the fallback) instead
	// of two GETs per plugin.
	statuses := m.GetStatusBatch(ids)
	out := make([]LuaPluginMeta, 0, len(ids))
	for _, id := range ids {
		missing := m.MissingRequiredSettings(id)
		out = append(out, LuaPluginMeta{
			LuaManifest:     manifests[id],
			Status:          statuses[id],
			RunState:        m.RunStateOf(id),
			MissingRequired: missing,
			Egress:          m.PluginEgress(id),
			DiscardedStates: m.DiscardedStates(id),
		})
	}
	return out
}

// DiscardedStates returns how many of pluginID's Lua states were discarded
// after a timeout since it was loaded (0 for an unknown plugin).
func (m *LuaPluginManager) DiscardedStates(pluginID string) uint64 {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return 0
	}
	return p.discardedStates.Load()
}

// GetStatus reads the current runtime status for pluginID. An explicit status
// set by the plugin (set_plugin_status) always wins; otherwise statusFallback
// derives one.
func (m *LuaPluginManager) GetStatus(pluginID string) PluginStatus {
	if managers.Redis != nil {
		if raw, err := managers.Redis.Get(context.Background(), pluginStatusKey(pluginID)); err == nil && raw != "" {
			var s PluginStatus
			if json.Unmarshal([]byte(raw), &s) == nil && s.Label != "" {
				return s
			}
		}
	}
	return m.statusFallback(pluginID, nil)
}

// statusFallback derives a status for a plugin that never called
// set_plugin_status: a running plugin with scheduled tasks and no successful
// run yet is still warming up ("syncing"). h is the plugin's health when the
// caller already read it (batch paths); nil reads it here, with one GET.
func (m *LuaPluginManager) statusFallback(pluginID string, h *pluginHealth) PluginStatus {
	if m.RunStateOf(pluginID) == RunStateRunning && m.hasScheduledTasks(pluginID) {
		if h == nil {
			health := m.getHealth(pluginID)
			h = &health
		}
		if h.LastOkUnix == 0 {
			return PluginStatus{Label: StatusSyncing, Detail: "Prima indicizzazione in corso…"}
		}
	}
	return PluginStatus{Label: StatusReady}
}

// hasScheduledTasks reports whether the manifest declares at least one task
// with a real cron schedule (manual-only tasks with cron:"" don't count).
func (m *LuaPluginManager) hasScheduledTasks(pluginID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.plugins[pluginID]
	if !ok {
		return false
	}
	for _, t := range p.Manifest.Tasks {
		if t.Cron != "" {
			return true
		}
	}
	return false
}

// SetStatus persists pluginID's runtime status to Redis (no TTL).
func (m *LuaPluginManager) SetStatus(pluginID, label, detail string) {
	if managers.Redis == nil {
		return
	}
	b, _ := json.Marshal(PluginStatus{Label: label, Detail: detail})
	_ = managers.Redis.Set(context.Background(), pluginStatusKey(pluginID), string(b), 0)
}

// LoadPlugin loads (or reloads) a single plugin from dir. Public wrapper around loadPlugin.
func (m *LuaPluginManager) LoadPlugin(dir string) error {
	return m.loadPlugin(dir)
}

// UnloadPlugin stops and removes a Lua plugin by ID. Does not delete files.
func (m *LuaPluginManager) UnloadPlugin(pluginID string) {
	m.mu.Lock()
	p, ok := m.plugins[pluginID]
	if ok {
		close(p.stopHR)
		close(p.cronStop)
		p.Pool.Close()
		p.LogBuf.Close() // a reload opens a new one
		delete(m.plugins, pluginID)
	}
	m.mu.Unlock()
	forgetWarmup(pluginID)
	pluginIndexes.dropPlugin(pluginID)
	pluginLimiters.dropPlugin(pluginID)
}

// Shutdown stops all hot-reload watchers, task schedulers, and closes all pools.
func (m *LuaPluginManager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.plugins {
		close(p.stopHR)
		close(p.cronStop)
		p.Pool.Close()
		p.LogBuf.Close()
	}
	m.plugins = make(map[string]*LuaPlugin)
}

func (m *LuaPluginManager) count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.plugins)
}

// ─────────────────────────────────────────────────────────────────────────────
// helpers
// ─────────────────────────────────────────────────────────────────────────────

// ReadLuaManifest reads and parses manifest.yaml from dir. Public for use by api layer.
func ReadLuaManifest(dir string) (LuaManifest, error) {
	return readLuaManifest(dir)
}

// VPNOptInSettingID is the synthetic setting injected for a manifest with
// vpn_optional: true (stored as lua:{pluginID}:global:vpn_enabled, off by
// default).
const VPNOptInSettingID = "vpn_enabled"

// pluginIDPattern whitelists manifest ids: lowercase alphanumerics with
// '.', '_' or '-' only between two of them. Ids end up in HTML attributes
// and in filesystem/Redis/setting keys, so every manifest load rejects
// anything else here.
var pluginIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]*[a-z0-9])?$`)

// settingIDPattern whitelists settings.global[].id the same way: the id is
// rendered into the dashboard and becomes part of a setting key.
var settingIDPattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// CheckMinCore fails when the running core is older than the plugin's
// min_core. A development build (a version that doesn't parse) passes.
func CheckMinCore(mf LuaManifest) error {
	want := strings.TrimSpace(mf.MinCore)
	if want == "" || !core.IsComparableVersion(core.Version) {
		return nil
	}
	if !core.IsComparableVersion(want) {
		return fmt.Errorf("plugin %s: min_core %q non è una versione valida (es. \"1.9.0\")", mf.ID, mf.MinCore)
	}
	if core.IsNewerVersion(want, core.Version) {
		return fmt.Errorf("plugin %s richiede mycelium %s o successivo (in uso: %s): aggiorna il server", mf.ID, want, core.Version)
	}
	return nil
}

func readLuaManifest(dir string) (LuaManifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		return LuaManifest{}, err
	}
	var mf LuaManifest
	if err := yaml.Unmarshal(data, &mf); err != nil {
		return LuaManifest{}, err
	}
	if mf.ID == "" {
		return LuaManifest{}, fmt.Errorf("manifest.yaml missing 'id' in %s", dir)
	}
	if !pluginIDPattern.MatchString(mf.ID) {
		return LuaManifest{}, fmt.Errorf("manifest.yaml 'id' %q in %s is invalid: must match %s", mf.ID, dir, pluginIDPattern.String())
	}
	for _, f := range mf.Settings.Global {
		if !settingIDPattern.MatchString(f.ID) {
			return LuaManifest{}, fmt.Errorf("manifest.yaml setting id %q in %s is invalid: must match %s", f.ID, dir, settingIDPattern.String())
		}
	}
	if len(mf.Segments.Unwrap) > 0 {
		var problems []string
		mf.Segments.Unwrap, problems = core.ValidSegmentUnwraps(mf.Segments.Unwrap)
		for _, p := range problems {
			log.Printf("[lua] plugin %s: %s (regola ignorata)", mf.ID, p)
		}
	}
	if seal := mf.Playlist.SealedURIs; seal != nil {
		if err := seal.Validate(); err != nil {
			log.Printf("[lua] plugin %s: playlist.sealed_uris: %v (regola ignorata)", mf.ID, err)
			mf.Playlist.SealedURIs = nil
		}
	}
	if mf.VPNOptional && mf.DirectEgress {
		mf.Settings.Global = append(mf.Settings.Global, LuaSettingField{
			ID:    VPNOptInSettingID,
			Label: "Instrada il flusso video di questo plugin tramite VPN — più lento, attiva solo se la sorgente blocca l'IP del server",
			Type:  "bool",
		})
	}
	if mf.WarmResolve {
		mf.Settings.Global = append(mf.Settings.Global, LuaSettingField{
			ID:      WarmResolveSettingID,
			Label:   "Estrai lo stream in anticipo quando si apre un dettaglio (il Play parte subito)",
			Type:    "bool",
			Default: "true",
		})
	}
	return mf, nil
}

// WarmResolveSettingID is the synthetic setting injected for a manifest with
// warm_resolve: true (lua:{pluginID}:global:warm_resolve, on by default).
const WarmResolveSettingID = "warm_resolve"

// WarmResolveEnabled reports whether pluginID may be warmed ahead of Play:
// loaded, running, resolve declared, warm_resolve in the manifest and not
// switched off from the dashboard.
func (m *LuaPluginManager) WarmResolveEnabled(pluginID string) bool {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok || !p.Manifest.WarmResolve {
		return false
	}
	if _, declared := p.Manifest.Entrypoints[EPResolveStream]; !declared {
		return false
	}
	if !m.IsOperational(pluginID) {
		return false
	}
	return managers.Settings.GetBool("lua:"+pluginID+":global:"+WarmResolveSettingID, true)
}

// ShareLiveEnabled reports whether pluginID shares its live links (on unless
// the manifest says share_live: false).
func (m *LuaPluginManager) ShareLiveEnabled(pluginID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.plugins[pluginID]
	return ok && (p.Manifest.ShareLive == nil || *p.Manifest.ShareLive)
}

// EgressSettingID is the per-plugin key naming which egress profile the
// plugin's video flow takes (managers.EgressProfiles): a name, or
// managers.EgressDirect. Stored at lua:{id}:global:egress.
const EgressSettingID = "egress"

// PluginEgress returns the egress-profile name of pluginID's video flow:
// an explicit lua:{id}:global:egress, else the legacy vpn_enabled toggle,
// else the manifest default ("direct" for direct_egress plugins, "warp"
// otherwise).
func (m *LuaPluginManager) PluginEgress(pluginID string) string {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	def := "warp"
	if ok && p.Manifest.DirectEgress {
		def = managers.EgressDirect
	}
	if v := managers.Settings.GetString("lua:"+pluginID+":global:"+EgressSettingID, ""); v != "" {
		return v
	}
	// legacy: vpn_enabled=true meant "route video via WARP".
	if managers.Settings.GetString("lua:"+pluginID+":global:"+VPNOptInSettingID, "") == "true" {
		return "warp"
	}
	return def
}

// pluginCallProxy resolves the (requireProxy, proxyURL) of a call scope for
// entrypoint ep of pluginID:
//   - direct_egress without an explicit egress: direct; a vpn_optional
//     plugin still routes its video-flow entrypoints through PluginEgress,
//     matching the HLS proxy's egress;
//   - direct_egress with an explicit egress: every entrypoint uses it;
//   - otherwise the VPN covers every call.
//
// A selected but disabled egress yields (true, "") so the SDK blocks the
// call instead of going direct.
func (m *LuaPluginManager) pluginCallProxy(pluginID, ep string) (requireProxy bool, proxyURL string) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()

	explicit := managers.Settings.GetString("lua:"+pluginID+":global:"+EgressSettingID, "") != ""
	name := m.PluginEgress(pluginID)
	if ok && p.Manifest.DirectEgress && !explicit &&
		(!p.Manifest.VPNOptional || !isVideoFlowEntrypoint(ep)) {
		name = managers.EgressDirect
	}
	if name == "" || name == managers.EgressDirect {
		return false, ""
	}
	url, avail := managers.ResolveEgressProxy(name)
	if !avail || url == "" {
		return true, "" // selected egress unavailable → fail closed
	}
	return true, url
}

// shouldUseVPNForVideo reports whether the plugin's video flow is not direct.
func (m *LuaPluginManager) shouldUseVPNForVideo(pluginID string) bool {
	return m.PluginEgress(pluginID) != managers.EgressDirect
}

// ShouldUseVPNForVideo is the exported form of shouldUseVPNForVideo, used to
// tag proxied URLs with vpn=1.
func (m *LuaPluginManager) ShouldUseVPNForVideo(pluginID string) bool {
	return m.shouldUseVPNForVideo(pluginID)
}

// LuaManifestDownload is a manifest's optional `download:` section.
type LuaManifestDownload struct {
	Enabled bool `yaml:"enabled"`
	// PreferredHours is the window ("HH:MM-HH:MM", server local time, may wrap
	// midnight) when the source usually serves its best quality.
	PreferredHours string `yaml:"preferred_hours"`
	// Note is a fixed hint shown with the download options; a resolve can add a
	// live one through extra["download_notice"].
	Note string `yaml:"note"`
}

// DownloadConfig returns pluginID's download section (zero value when the
// plugin is unknown or doesn't declare one).
func (m *LuaPluginManager) DownloadConfig(pluginID string) LuaManifestDownload {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return LuaManifestDownload{}
	}
	return p.Manifest.Download
}

// IsAudio reports whether pluginID is a music or podcast plugin (its
// "music" / "podcast" capability).
func (m *LuaPluginManager) IsAudio(pluginID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.plugins[pluginID]
	return ok && (slices.Contains(p.Manifest.Exposes.Capabilities, "music") ||
		slices.Contains(p.Manifest.Exposes.Capabilities, "podcast"))
}

// ShouldSkipProxy reports whether pluginID's resolved stream URL should
// bypass mycelium's own HLS/segment proxy (see LuaManifest.DirectStream).
func (m *LuaPluginManager) ShouldSkipProxy(pluginID string) bool {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	return ok && p.Manifest.DirectStream
}

// SegmentUnwrap returns pluginID's segment unwrap rules (nil for none or an
// unknown plugin). The slice is the manifest's: callers must not modify it.
func (m *LuaPluginManager) SegmentUnwrap(pluginID string) []core.SegmentUnwrap {
	if m == nil || pluginID == "" {
		return nil
	}
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	return p.Manifest.Segments.Unwrap
}

// PlaylistSeal returns pluginID's sealed-playlist rule (nil for none or an
// unknown plugin).
func (m *LuaPluginManager) PlaylistSeal(pluginID string) *core.PlaylistSeal {
	if m == nil || pluginID == "" {
		return nil
	}
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	return p.Manifest.Playlist.SealedURIs
}

func fileMod(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func mapToLuaTable(L *lua.LState, m map[string]any) *lua.LTable {
	t := L.NewTable()
	for k, v := range m {
		t.RawSetString(k, goToLua(L, v))
	}
	return t
}

func goToLua(L *lua.LState, v any) lua.LValue {
	if v == nil {
		return lua.LNil
	}
	switch val := v.(type) {
	case string:
		return lua.LString(val)
	case int:
		return lua.LNumber(val)
	case int32:
		return lua.LNumber(val)
	case int64:
		return lua.LNumber(val)
	case float32:
		return lua.LNumber(val)
	case float64:
		return lua.LNumber(val)
	case bool:
		if val {
			return lua.LTrue
		}
		return lua.LFalse
	case map[string]any:
		return mapToLuaTable(L, val)
	case []any:
		t := L.NewTable()
		for _, item := range val {
			t.Append(goToLua(L, item))
		}
		return t
	default:
		b, _ := json.Marshal(v)
		return lua.LString(string(b))
	}
}

func luaToGo(v lua.LValue) any {
	return luaToGoGuarded(v, newLuaConvGuard())
}

func luaToGoGuarded(v lua.LValue, g *luaConvGuard) any {
	switch val := v.(type) {
	case *lua.LNilType:
		return nil
	case lua.LBool:
		return bool(val)
	case lua.LNumber:
		return float64(val)
	case lua.LString:
		return string(val)
	case *lua.LTable:
		if !g.enter(val) {
			return nil // cycle / too deep / too many tables
		}
		defer g.leave(val)
		return luaTableToGo(val, g)
	default:
		return v.String()
	}
}

func luaTableToGo(t *lua.LTable, g *luaConvGuard) any {
	isArray := true
	maxIdx := 0
	// Next hands back the key the table already holds, where ForEach would box a
	// fresh LValue per entry, and one key that is not an index already decides the
	// table is an object, so the scan stops there.
	for k, _ := t.Next(lua.LNil); k != lua.LNil; k, _ = t.Next(k) {
		n, ok := k.(lua.LNumber)
		if !ok {
			isArray = false
			break
		}
		idx := int(n)
		if float64(idx) != float64(n) || idx < 1 {
			isArray = false
			break
		}
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	if isArray && maxIdx == t.Len() {
		arr := make([]any, 0, maxIdx)
		for i := 1; i <= maxIdx; i++ {
			arr = append(arr, luaToGoGuarded(t.RawGetInt(i), g))
		}
		return arr
	}
	m := make(map[string]any)
	for k, v := t.Next(lua.LNil); k != lua.LNil; k, v = t.Next(k) {
		m[k.String()] = luaToGoGuarded(v, g)
	}
	return m
}
