package pileus

import (
	"sync"
	"time"

	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// Shared live links. For a plugin with share_live, a Play of a live stream
// someone is already watching reuses the link resolved for them instead of
// asking the site for a new one: every player then reads the same upstream
// playlist, which the proxy fetches once for all (api/proxy_live.go), so two
// devices on one live cost one download.
//
// Two devices are normally two profiles (a profile plays on one device at a
// time), so the link is shared between profiles. The exception is a link the
// plugin got with something of the profile (ResolvedStream.PerProfile: a login,
// a cookie of its own): that one stays with its profile. Likewise a link made
// for what the device can play or where it is (ResolvedStream.PerDevice) is
// shared only between devices alike: a phone must not get the TV's 4K HEVC.

// liveShareIdle: the shared link is dropped when no player of the stream
// fetched anything for this long.
const liveShareIdle = 45 * time.Second

// liveShareGrace covers the moment between storing a link and registering the
// session of the Play it was resolved for: until then nobody "watches" it.
const liveShareGrace = 5 * time.Second

type liveShare struct {
	pluginID, streamID string
	rs                 *ResolvedStream
	at                 time.Time // when it was resolved
}

var liveShares = struct {
	sync.Mutex
	m map[string]liveShare
}{m: map[string]liveShare{}}

// shareLiveEnabled is a seam for tests.
var shareLiveEnabled = engine.LuaPlugins.ShareLiveEnabled

// liveShareKey is the entry a link lives under, as wide as the link allows:
// every viewer, the devices alike, the profile, or the profile on devices alike.
func liveShareKey(pluginID, streamID string, v Viewer, perProfile, perDevice bool) string {
	key := pluginID + "\x00" + streamID
	if perProfile {
		key = resolveFlightKey(pluginID, streamID, v.ProfileID)
	}
	if perDevice {
		// Marked even with an empty DeviceKey: a device that says nothing must
		// not leave its link to all the others.
		key += "\x00\x00device" + v.DeviceKey()
	}
	return key
}

// liveShareFindLocked returns the entry v can use, the closest to it first.
// Call with liveShares held.
func liveShareFindLocked(pluginID, streamID string, v Viewer) (key string, e liveShare, ok bool) {
	for _, own := range [...]struct{ profile, device bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
		key = liveShareKey(pluginID, streamID, v, own.profile, own.device)
		if e, ok = liveShares.m[key]; ok {
			return key, e, true
		}
	}
	return "", liveShare{}, false
}

// liveShared returns the link to reuse for a Play of pluginID/streamID by
// v, or nil.
func liveShared(pluginID, streamID string, v Viewer) *ResolvedStream {
	if !shareLiveEnabled(pluginID) {
		return nil
	}
	liveShares.Lock()
	defer liveShares.Unlock()
	key, e, ok := liveShareFindLocked(pluginID, streamID, v)
	if !ok {
		return nil
	}
	if !managers.Sessions.LiveWatched(pluginID, streamID, liveShareIdle) {
		delete(liveShares.m, key)
		return nil
	}
	return e.rs
}

// liveShareStore remembers a freshly resolved live link for the next Plays,
// drops those of streams nobody watches any more, and returns the link this
// Play must use. That is rs, unless another profile resolved the same live
// meanwhile (two devices starting together): the first link stored wins, or
// each device would download the stream on its own.
func liveShareStore(pluginID, streamID string, v Viewer, rs *ResolvedStream) *ResolvedStream {
	if rs == nil || !rs.IsLive || !shareLiveEnabled(pluginID) {
		return rs
	}
	key := liveShareKey(pluginID, streamID, v, rs.PerProfile, rs.PerDevice)
	liveShares.Lock()
	defer liveShares.Unlock()
	if cur, ok := liveShares.m[key]; ok &&
		(time.Since(cur.at) < liveShareGrace || managers.Sessions.LiveWatched(pluginID, streamID, liveShareIdle)) {
		return cur.rs
	}
	liveShares.m[key] = liveShare{pluginID: pluginID, streamID: streamID, rs: rs, at: time.Now()}
	for k, e := range liveShares.m {
		if k != key && time.Since(e.at) >= liveShareGrace && !managers.Sessions.LiveWatched(e.pluginID, e.streamID, liveShareIdle) {
			delete(liveShares.m, k)
		}
	}
	return rs
}

// LiveShareGroup identifies the link of pluginID/streamID that v is on with
// other profiles, ok=false when it is on none. When its token expires one
// resolve must serve them all, or the devices would part ways on two links.
func LiveShareGroup(pluginID, streamID string, v Viewer) (group string, ok bool) {
	liveShares.Lock()
	defer liveShares.Unlock()
	key, e, ok := liveShareFindLocked(pluginID, streamID, v)
	if !ok || e.rs == nil || e.rs.PerProfile {
		return "", false
	}
	return key, true
}

// RefreshLiveShare replaces the URL and headers of the shared live link v is
// on, if there is one, with what the proxy just re-resolved (an expired token
// renewed mid-stream): the next Play gets a link that works instead of the one
// handed out when the stream started. perProfile, perDevice: what the plugin
// used for the new link, which is then shared no wider than that.
func RefreshLiveShare(pluginID, streamID string, v Viewer, url string, headers map[string]string, perProfile, perDevice bool) {
	liveShares.Lock()
	defer liveShares.Unlock()
	key, e, ok := liveShareFindLocked(pluginID, streamID, v)
	if !ok || e.rs == nil || url == "" {
		return
	}
	fresh := *e.rs
	fresh.URL, fresh.Headers = url, headers
	if (perProfile && !fresh.PerProfile) || (perDevice && !fresh.PerDevice) {
		fresh.PerProfile, fresh.PerDevice = fresh.PerProfile || perProfile, fresh.PerDevice || perDevice
		delete(liveShares.m, key)
		key = liveShareKey(pluginID, streamID, v, fresh.PerProfile, fresh.PerDevice)
	}
	e.rs, e.at = &fresh, time.Now()
	liveShares.m[key] = e
}
