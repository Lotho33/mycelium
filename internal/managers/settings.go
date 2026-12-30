package managers

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"log"
	"mycelium/internal/core"
)

const dockerSecretsDir = "/run/secrets"

// configPath overrides the config file location (tests); "" derives it from
// core.BasePath at every use. Never computed once at package init: a test
// that moves core.BasePath must not keep writing to the real data/.
var configPath string

func configFile() string {
	if configPath != "" {
		return configPath
	}
	return core.AppPath("data", "config.json")
}

func envFile() string { return core.AppPath(".env") }

type SettingsManager struct {
	data map[string]any
	mu   sync.RWMutex
	// loadErr is set when config.json exists but can't be read or parsed:
	// the server must not start (it would look unconfigured and reopen
	// /setup), and nothing may overwrite the file.
	loadErr error
}

var Settings = &SettingsManager{
	data: make(map[string]any),
}

// Load reads the settings, highest priority last applied:
func (s *SettingsManager) Load() {
	s.mu.Lock()
	defer s.mu.Unlock()

	merged := make(map[string]any)

	// 4. config.json
	s.loadErr = nil
	if _, err := readConfigFile(merged); err != nil {
		s.loadErr = err
		log.Printf("Errore lettura config.json: %v", err)
	}

	// 3. .env file
	if envData, err := os.ReadFile(envFile()); err == nil {
		for line := range strings.SplitSeq(string(envData), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if key, val, ok := strings.Cut(line, "="); ok {
				merged[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(val), `"'`)
			}
		}
	}

	// 2. environment variables
	for key := range merged {
		if envVal := os.Getenv(strings.ToUpper(key)); envVal != "" {
			merged[key] = envVal
		}
	}

	// 1. Docker secrets
	if entries, err := os.ReadDir(dockerSecretsDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				secretPath := filepath.Join(dockerSecretsDir, entry.Name())
				if secretVal, err := os.ReadFile(secretPath); err == nil {
					val := strings.TrimSpace(string(secretVal))
					if val != "" {
						merged[entry.Name()] = val
					}
				}
			}
		}
	}

	s.data = merged
}

// ResetAll wipes every persisted setting (factory reset): config.json becomes
// an empty object and is reloaded. Env vars and Docker secrets still apply;
// master_admin_hash is gone, so the next request goes to /setup.
func (s *SettingsManager) ResetAll() error {
	// The wipe must hold s.mu like SaveInternal does for its whole
	// read-modify-write: unlocked, a concurrent save reads the pre-reset file,
	// the wipe lands under it, and the save writes those old settings back —
	// resurrecting them (admin hash included) after a "successful" reset. The
	// two also share configFile()+".tmp". Load takes the lock itself, so it
	// goes after the Unlock.
	s.mu.Lock()
	os.MkdirAll(filepath.Dir(configFile()), 0755)
	tmpPath := configFile() + ".tmp"
	err := os.WriteFile(tmpPath, []byte("{}"), 0600)
	if err == nil {
		if err = os.Rename(tmpPath, configFile()); err != nil {
			os.Remove(tmpPath)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.Load()
	return nil
}

// allowedKeyPrefixes whitelists keys writable via the settings API.
var (
	allowedKeyPrefixes = []string{
		"server_port",
		"server_host", // fallback address for the proxy URLs (clients that send none)
		// master_admin_hash is deliberately not writable here: only the one-shot
		// setup and POST /admin/password/change write it, through SaveInternal.
		"plugin_",   // plugin_<id>_disabled flags
		"mycelium.", // per-plugin settings: {pluginID}_{key}
		"lua:",      // Lua plugin settings: lua:{pluginID}:global:{key}
		// No generic "pileus_" prefix: it would cover the master secret and the TLS
		// key. Writable pileus_* keys are listed by exact name in allowedExactKeys.
		"vpn_proxy_url",    // VPN proxy address, restored at boot
		"http_profile",     // upstream fetch path: "standard" forces direct fetches
		"browser_service_", // browser service address/API key (BrowserServiceConfig)
		"prebuffer_",       // HLS pre-buffer: prebuffer_enabled/_segments_vod/_segments_live/_max_wait_ms/_max_bytes/_readahead_secs
		"egress_profiles",  // JSON: network exit registry (egress.go)
		"egress_ipv6",      // "1"/"0": prefer IPv6 on direct connections
		"download_",        // offline downloads (internal/downloads)
	}

	// allowedExactKeys: keys writable only by exact name, where a prefix would
	// also match sensitive neighbours.
	allowedExactKeys = map[string]bool{
		"pileus_web_repo":        true, // "owner/repo" of the Pileus web build
		"pileus_web_auto_update": true, // keep the web app on the latest release (api/pileus_web.go)
		"warm_resolve_enabled":   true, // WarmStream global switch (pileus/warm_stream.go)
		"warm_resolve_per_hour":  true, // WarmStream per-plugin hourly budget
	}
)

// isAllowedKey reports whether key is in the allowlist.
func isAllowedKey(key string) bool {
	if allowedExactKeys[key] {
		return true
	}
	for _, prefix := range allowedKeyPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// ErrDisallowedSetting wraps every rejection by Save's allowlist, so callers
// can tell invalid input apart from I/O failures (errors.Is).
var ErrDisallowedSetting = errors.New("chiave di configurazione non consentita")

func (s *SettingsManager) Save(newData map[string]any) error {
	for k := range newData {
		if !isAllowedKey(k) {
			return fmt.Errorf("%w: %q", ErrDisallowedSetting, k)
		}
	}
	return s.SaveInternal(newData)
}

// SaveInternal writes newData like Save but without the allowlist check,
// for the few trusted server-side paths (setup, password change). Never
// wire it to an endpoint that accepts arbitrary keys.
func (s *SettingsManager) SaveInternal(newData map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Start from the file's own data only, so the env/secrets overlay is never
	// persisted. A file that exists but doesn't parse is left alone: writing
	// would replace it with newData alone and lose the admin hash and secrets.
	fileData := make(map[string]any)
	if _, err := readConfigFile(fileData); err != nil {
		return err
	}
	maps.Copy(fileData, newData)

	os.MkdirAll(filepath.Dir(configFile()), 0755)

	data, err := json.MarshalIndent(fileData, "", "    ")
	if err != nil {
		return err
	}

	tmpPath := configFile() + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		log.Printf("Errore scrittura config tmp: %v", err)
		return err
	}
	if err := os.Rename(tmpPath, configFile()); err != nil {
		log.Printf("Errore rename config: %v", err)
		os.Remove(tmpPath)
		return err
	}

	// Update in-memory runtime state (env/secrets overlay preserved).
	maps.Copy(s.data, newData)
	log.Println("⚙️ Configurazioni salvate correttamente.")
	return nil
}

// readConfigFile decodes config.json into into. A missing file is not an
// error (found=false).
func readConfigFile(into map[string]any) (found bool, err error) {
	raw, err := os.ReadFile(configFile())
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("lettura %s: %w", configFile(), err)
	}
	if err := json.Unmarshal(raw, &into); err != nil {
		return true, fmt.Errorf("%s non è JSON valido (correggilo o ripristina un backup): %w", configFile(), err)
	}
	return true, nil
}

// LoadError reports why the last Load couldn't read config.json (nil when
// it could, or when there is none yet).
func (s *SettingsManager) LoadError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadErr
}

func (s *SettingsManager) Get(key string, def any) any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if val, ok := s.data[key]; ok {
		return val
	}
	return def
}

// SetInMemory sets key for this process only, never written to disk — for
// tools that run plugins outside a server (cmd/plugintest).
func (s *SettingsManager) SetInMemory(key string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = v
}

// Defaults of the two listening ports, in one place (they used to be
// repeated as literals at every reader).
const (
	DefaultServerPort = "8000"
	DefaultGRPCPort   = "50051"
)

// ServerPort is the HTTP listening port (server_port), DefaultServerPort when
// unset or not a valid port.
func (s *SettingsManager) ServerPort() string { return s.port("server_port", DefaultServerPort) }

// GRPCPort is the Pileus gRPC listening port (pileus_grpc_port),
// DefaultGRPCPort when unset or not a valid port.
func (s *SettingsManager) GRPCPort() string { return s.port("pileus_grpc_port", DefaultGRPCPort) }

func (s *SettingsManager) port(key, def string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(s.GetString(key, ""))); err == nil && n > 0 && n < 65536 {
		return strconv.Itoa(n)
	}
	return def
}

func (s *SettingsManager) GetString(key string, def string) string {
	val := s.Get(key, def)
	if str, ok := val.(string); ok {
		return str
	}
	return def
}

// GetBool reads a boolean setting through core.ParseBoolish ("1", "true",
// "yes", "on", any case, are true); unset or anything else gives def.
func (s *SettingsManager) GetBool(key string, def bool) bool {
	raw := s.GetString(key, "")
	if raw == "" {
		return def
	}
	return core.ParseBoolish(raw)
}

func (s *SettingsManager) MasterAdminHash() string {
	return s.GetString("master_admin_hash", "")
}

func (s *SettingsManager) IsSetupDone() bool {
	return s.MasterAdminHash() != ""
}
