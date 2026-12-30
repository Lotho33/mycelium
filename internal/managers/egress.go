package managers

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"mycelium/internal/core"
)

// Egress profiles are the network exits a plugin's traffic can take:
// "direct" (the box's own address, built in) and proxies (a WARP SOCKS5
// proxy, any socks5/http proxy, WireGuard via wireproxy). Plugins pick one
// by name; one pointing at a disabled profile falls back to "direct" for
// plugin traffic (VPN-required plugins fail closed instead, see
// DirectEgress). Stored as one JSON blob in the "egress_profiles" setting.

const egressSettingKey = "egress_profiles"

// EgressDirect is the reserved name of the built-in no-proxy exit.
const EgressDirect = "direct"

type EgressProfile struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`      // "warp" | "proxy" | "wireproxy"
	ProxyURL string `json:"proxy_url"` // socks5://… | http://… ; empty only for the built-in "direct"
	Enabled  bool   `json:"enabled"`
	// Port is the loopback port a "wireproxy" subprocess binds its SOCKS5
	// listener on (0 for other kinds), persisted across restarts.
	Port int `json:"port,omitempty"`
}

var egressMu sync.Mutex

// InitEgressDefaults seeds a "warp" profile from VPN_PROXY_URL / the saved
// vpn_proxy_url the first time. Call once at boot.
func InitEgressDefaults(envProxyURL string) {
	egressMu.Lock()
	defer egressMu.Unlock()
	list := loadEgressLocked()
	for _, p := range list {
		if p.Name == "warp" {
			return // already have one
		}
	}
	url := strings.TrimSpace(envProxyURL)
	if url == "" && Settings != nil {
		url = Settings.GetString("vpn_proxy_url", "")
	}
	if url == "" {
		return
	}
	list = append(list, EgressProfile{Name: "warp", Kind: "warp", ProxyURL: url, Enabled: true})
	saveEgressLocked(list)
}

func loadEgressLocked() []EgressProfile {
	if Settings == nil {
		return nil
	}
	raw := Settings.GetString(egressSettingKey, "")
	if raw == "" {
		return nil
	}
	var out []EgressProfile
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

func saveEgressLocked(list []EgressProfile) error {
	if Settings == nil {
		return nil
	}
	b, _ := json.Marshal(list)
	if err := Settings.Save(map[string]any{egressSettingKey: string(b)}); err != nil {
		fmt.Fprintf(os.Stderr, "[egress] save failed: %v\n", err)
		return err
	}
	return nil
}

// EgressProfiles returns the built-in "direct" first, then the stored ones
// (sorted by name).
func EgressProfiles() []EgressProfile {
	egressMu.Lock()
	list := loadEgressLocked()
	egressMu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	out := make([]EgressProfile, 0, len(list)+1)
	out = append(out, EgressProfile{Name: EgressDirect, Kind: EgressDirect, Enabled: true})
	return append(out, list...)
}

// UpsertEgressProfile adds or replaces a proxy profile ("proxy" or
// "warp"). "direct" is reserved, and a wireproxy profile is managed only
// through UpsertWireproxyEgress.
func UpsertEgressProfile(p EgressProfile) error {
	p.Name = strings.TrimSpace(strings.ToLower(p.Name))
	if p.Name == "" || p.Name == EgressDirect || sanitizeEgressName(p.Name) != p.Name {
		return fmt.Errorf("nome egress non valido")
	}
	p.ProxyURL = strings.TrimSpace(p.ProxyURL)
	if p.ProxyURL == "" {
		return fmt.Errorf("proxy_url obbligatorio")
	}
	if !strings.Contains(p.ProxyURL, "://") {
		p.ProxyURL = "socks5://" + p.ProxyURL
	}
	switch p.Kind {
	case "":
		p.Kind = "proxy"
	case "proxy", "warp":
	default:
		return fmt.Errorf("tipo egress non valido: %q", p.Kind)
	}
	egressMu.Lock()
	defer egressMu.Unlock()
	list := loadEgressLocked()
	for i := range list {
		if list[i].Name == p.Name {
			if list[i].Kind == "wireproxy" {
				return fmt.Errorf("%q è un'uscita WireGuard: si aggiorna ricaricando il file .conf", p.Name)
			}
			// Replacing an exit must not flip its off switch back on: editing
			// where it points keeps it as the operator left it, and turning it
			// on and off stays SetEgressEnabled's job (which also moves the
			// wireproxy subprocess along with the flag).
			p.Enabled = list[i].Enabled
			list[i] = p
			return saveEgressLocked(list)
		}
	}
	return saveEgressLocked(append(list, p))
}

// egressToggleMu serializes the operations that touch both the registry and a
// wireproxy process (SetEgressEnabled, UpsertWireproxyEgress,
// DeleteEgressProfile): the process start and stop run outside egressMu, so two
// of them could otherwise interleave. Two toggles would leave the saved flag and
// the process disagreeing, two uploads would be assigned the same port, and an
// upload would bring back an exit deleted meanwhile. Taken before egressMu.
var egressToggleMu sync.Mutex

// SetEgressEnabled flips a profile's enabled flag. For a wireproxy-backed
// profile it also brings the subprocess up or down to match.
func SetEgressEnabled(name string, enabled bool) error {
	egressToggleMu.Lock()
	defer egressToggleMu.Unlock()
	name = strings.ToLower(strings.TrimSpace(name))
	egressMu.Lock()
	list := loadEgressLocked()
	idx := -1
	for i := range list {
		if list[i].Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		egressMu.Unlock()
		return fmt.Errorf("egress %q non trovato", name)
	}
	prev := list[idx]
	want := prev
	want.Enabled = enabled
	egressMu.Unlock()
	// An enabled wireproxy exit is where every VPN-routed call leaves the box:
	// start its process first and persist the flag only once it answers. Saving
	// the flag up front would leave ResolveEgressProxy handing out a port nobody
	// listens on when the start fails — wireproxy has no auto-restart, so nothing
	// would ever retry it. The apply runs unlocked: egressMu guards the resolve
	// hot path and a stop can wait seconds for the old process to exit.
	if enabled && want.Kind == "wireproxy" {
		if err := ApplyWireproxyEgress(want); err != nil {
			return fmt.Errorf("profilo non attivato: %w", err)
		}
	}
	egressMu.Lock()
	list = loadEgressLocked()
	var found *EgressProfile
	var serr error
	for i := range list {
		if list[i].Name == name {
			list[i].Enabled = enabled
			found = &list[i]
			serr = saveEgressLocked(list)
			break
		}
	}
	egressMu.Unlock()
	if found == nil {
		return fmt.Errorf("egress %q non trovato", name)
	}
	if serr != nil {
		if enabled && want.Kind == "wireproxy" {
			// The registry stays off: don't leave a tunnel up behind it.
			_ = ApplyWireproxyEgress(prev)
		}
		return fmt.Errorf("salvataggio fallito: %w", serr)
	}
	if !enabled && want.Kind == "wireproxy" {
		if err := ApplyWireproxyEgress(want); err != nil {
			return fmt.Errorf("profilo disattivato ma il processo wireproxy non si è fermato: %w", err)
		}
	}
	return nil
}

// DeleteEgressProfile removes one (not "direct"). A wireproxy-backed profile
// also stops the subprocess and drops the stored .conf.
func DeleteEgressProfile(name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == EgressDirect {
		return fmt.Errorf("non si può eliminare l'uscita diretta")
	}
	egressToggleMu.Lock()
	defer egressToggleMu.Unlock()
	egressMu.Lock()
	list := loadEgressLocked()
	wasWireproxy := false
	kept := list[:0]
	for _, p := range list {
		if p.Name == name {
			wasWireproxy = p.Kind == "wireproxy"
			continue
		}
		kept = append(kept, p)
	}
	serr := saveEgressLocked(kept)
	egressMu.Unlock()
	if serr != nil {
		return fmt.Errorf("salvataggio fallito: %w", serr)
	}
	if wasWireproxy {
		return DeleteWireproxyEgress(name)
	}
	return nil
}

// UpsertWireproxyEgress registers or updates a WireGuard egress under name:
// assigns it a stable loopback port, saves its config and starts its
// subprocess.
func UpsertWireproxyEgress(name, rawConf string) error {
	// The sanitised name is canonical, so registry key and file name match.
	name = sanitizeEgressName(name)
	if name == "" || name == EgressDirect {
		return fmt.Errorf("nome egress non valido (usa lettere, cifre, - o _)")
	}
	// Held until the profile is saved: the port is free only on paper before.
	egressToggleMu.Lock()
	defer egressToggleMu.Unlock()
	egressMu.Lock()
	list := loadEgressLocked()
	port, perr := assignWireproxyPort(list, name)
	if perr != nil {
		egressMu.Unlock()
		return perr
	}
	// The port goes into the forced [Socks5] BindAddress.
	if err := SaveWireproxyConf(name, rawConf, port); err != nil {
		egressMu.Unlock()
		return err
	}
	// Re-uploading over an exit the operator disabled keeps it disabled: the
	// new config is saved but the tunnel stays down, and enabling it goes
	// through SetEgressEnabled. A name that is not in the registry yet is
	// created enabled.
	enabled := true
	for _, e := range list {
		if e.Name == name {
			enabled = e.Enabled
			break
		}
	}
	p := EgressProfile{
		Name:     name,
		Kind:     "wireproxy",
		Port:     port,
		ProxyURL: fmt.Sprintf("socks5://127.0.0.1:%d", port),
		Enabled:  enabled,
	}
	egressMu.Unlock()
	// Bring the tunnel up before persisting the flag, like SetEgressEnabled does:
	// an exit saved as enabled while its process is down makes ResolveEgressProxy
	// hand out a port nobody listens on, and wireproxy has no auto-restart, so
	// nothing would ever retry it. The apply runs unlocked: egressMu guards the
	// resolve hot path and a stop can wait seconds for the old process to exit.
	applyErr := ApplyWireproxyEgress(p)
	if applyErr != nil {
		p.Enabled = false
	}

	egressMu.Lock()
	list = loadEgressLocked()
	replaced := false
	for i := range list {
		if list[i].Name == name {
			list[i] = p
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, p)
	}
	serr := saveEgressLocked(list)
	egressMu.Unlock()
	if serr != nil {
		if applyErr == nil {
			// The registry stays as it was: don't leave a tunnel up behind it.
			_ = ApplyWireproxyEgress(EgressProfile{Name: name, Kind: "wireproxy"})
		}
		return fmt.Errorf("salvataggio fallito: %w", serr)
	}
	if applyErr != nil {
		// Saved disabled on purpose: an unknown exit resolves to direct, so a
		// VPN-required plugin has to fail closed on this one instead.
		return fmt.Errorf("config salvata ma il processo wireproxy non è partito: %w", applyErr)
	}
	return nil
}

// ReapplyWireproxyAtBoot brings every wireproxy subprocess to its stored
// state (a subprocess dies with its parent). Profiles saved without a port
// get one, with their config rewritten, or are disabled when the config is
// missing.
func ReapplyWireproxyAtBoot() {
	// Recover with a deferred Unlock: egressMu guards ResolveEgressProxy, on the
	// hot path of every VPN-routed call.
	var list []EgressProfile
	func() {
		defer core.Guard("managers/reapply-wireproxy-boot")
		egressMu.Lock()
		defer egressMu.Unlock()
		list = loadEgressLocked()
		dirty := false
		for i := range list {
			if list[i].Kind != "wireproxy" || (list[i].Port >= wireproxyPortBase && list[i].Port <= wireproxyPortMax) {
				continue
			}
			if WireproxyConfigured(list[i].Name) {
				if port, err := assignWireproxyPort(list, list[i].Name); err == nil {
					// The port lives in the config's [Socks5] BindAddress: rewrite it.
					if raw, rerr := os.ReadFile(wireproxyConfPath(list[i].Name)); rerr == nil {
						if serr := SaveWireproxyConf(list[i].Name, string(raw), port); serr == nil {
							list[i].Port = port
							list[i].ProxyURL = fmt.Sprintf("socks5://127.0.0.1:%d", port)
							dirty = true
							continue
						}
					}
				}
			}
			list[i].Enabled = false // no config / no free port: don't route through it
			dirty = true
		}
		if dirty {
			saveEgressLocked(list)
		}
	}()

	for _, p := range list {
		if p.Kind != "wireproxy" {
			continue
		}
		if err := ApplyWireproxyEgress(p); err != nil {
			fmt.Fprintf(os.Stderr, "[egress] wireproxy %q boot re-apply: %v\n", p.Name, err)
		}
	}
}

// ResolveEgressProxy maps an egress name to a proxy URL for the browser
// service and the HLS relay:
//   - ("", true)  for "direct" or an empty/unknown name: go direct
//   - (url, true) for an enabled profile
//   - ("", false) for a disabled profile: fail closed for VPN-required
//     plugins, go direct otherwise
func ResolveEgressProxy(name string) (proxyURL string, ok bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == EgressDirect {
		return "", true
	}
	egressMu.Lock()
	list := loadEgressLocked()
	egressMu.Unlock()
	for _, p := range list {
		if p.Name == name {
			if !p.Enabled {
				return "", false
			}
			return p.ProxyURL, true
		}
	}
	return "", true // unknown name → direct
}
