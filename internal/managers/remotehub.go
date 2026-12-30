package managers

import (
	"context"
	"sort"
	"sync"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// RemoteHub is the remote control's meeting point (RemotePlayerState in
// media.proto): Pileus TV apps poll it for commands and report what they
// show; phones list the TVs, queue commands and follow a TV's state. In
// memory only, like PlaybackLeases: a restart forgets it, the TVs' next poll
// brings it back.

const (
	// RemoteOnlineTTL: a TV is listed while its last poll is this recent
	// (a poll lasts up to RemotePollWait, so this leaves one missed poll).
	RemoteOnlineTTL = 40 * time.Second
	// RemotePollWait bounds a long poll (PollRemote, WatchRemoteState).
	RemotePollWait = 25 * time.Second
	// remoteCommandTTL: a command the TV hasn't picked up by then is dropped
	// (a seek or a key press is meaningless later).
	remoteCommandTTL = 30 * time.Second
	// remoteQueueMax bounds a TV's pending commands.
	remoteQueueMax = 64
	// remoteRate: commands per second a phone may send (held ±10 keys).
	remoteRate = 20
	// remoteGrantTTL: a phone granted by a TV on another profile keeps
	// control this long after its last command (and while the TV stays on
	// that profile).
	remoteGrantTTL = 2 * time.Hour
	// remoteAskTTL: an access request unanswered by then is dropped; a
	// refusal blocks a new request for as long.
	remoteAskTTL = time.Minute
)

type remoteQueued struct {
	cmd *gen.RemoteCommand
	at  time.Time
}

type remoteGrant struct {
	profileID string // the TV's profile when it said yes
	until     time.Time
}

type remoteAsk struct {
	at     time.Time
	denied bool
}

type remoteTarget struct {
	deviceID   string
	platform   string
	navigation bool
	// profileID is the profile active on the TV ("" = the picker), from its
	// polls' authenticated x-profile-id.
	profileID string
	grants    map[string]remoteGrant // phone device id → grant
	asks      map[string]remoteAsk   // phone device id → request
	lastSeen  time.Time
	queue     []remoteQueued
	state     *gen.RemotePlayerState
	version   int64
	// wake is closed and replaced whenever a command is queued or the state
	// changes, waking the long polls waiting on it.
	wake chan struct{}
}

type remoteSender struct {
	windowStart time.Time
	count       int
}

type remoteHub struct {
	mu      sync.Mutex
	now     func() time.Time
	targets map[string]*remoteTarget
	senders map[string]*remoteSender
	// seqs is the command counter per TV. It lives here, not on the target:
	// a target gc or Forget drops is rebuilt from scratch, and numbering its
	// commands from 1 again would make pending() drop them as already handled
	// by a TV that kept its cursor.
	seqs map[string]int64
	// forgotten counts the Forget calls per device, like seqs it outlives the
	// target: a long poll that started before one must not recreate what it
	// dropped, or the wake Forget sends is what resurrects the device.
	forgotten map[string]int64
}

// RemoteHub is the process-wide hub.
var RemoteHub = newRemoteHub(time.Now)

func newRemoteHub(now func() time.Time) *remoteHub {
	return &remoteHub{
		now:       now,
		targets:   make(map[string]*remoteTarget),
		senders:   make(map[string]*remoteSender),
		seqs:      make(map[string]int64),
		forgotten: make(map[string]int64),
	}
}

func (h *remoteHub) target(deviceID string) *remoteTarget {
	t := h.targets[deviceID]
	if t == nil {
		t = &remoteTarget{deviceID: deviceID, wake: make(chan struct{})}
		h.targets[deviceID] = t
	}
	return t
}

func (t *remoteTarget) notify() {
	close(t.wake)
	t.wake = make(chan struct{})
}

func (h *remoteHub) online(t *remoteTarget) bool {
	return !t.lastSeen.IsZero() && h.now().Sub(t.lastSeen) < RemoteOnlineTTL
}

// pending returns the queued commands after afterSeq, dropping expired ones.
func (h *remoteHub) pending(t *remoteTarget, afterSeq int64) []*gen.RemoteCommand {
	now := h.now()
	kept := t.queue[:0]
	var out []*gen.RemoteCommand
	for _, q := range t.queue {
		if now.Sub(q.at) >= remoteCommandTTL || q.cmd.Seq <= afterSeq {
			continue // expired, or already handled by the TV
		}
		kept = append(kept, q)
		out = append(out, q.cmd)
	}
	t.queue = kept
	return out
}

// setProfile records the TV's active profile; a change drops the grants
// given on the previous one.
func (h *remoteHub) setProfile(t *remoteTarget, profileID string) {
	if t.profileID == profileID {
		return
	}
	t.profileID = profileID
	t.grants, t.asks = nil, nil
	t.version++
	t.notify()
}

// access is what sender, on senderProfile, may do with t.
func (h *remoteHub) access(t *remoteTarget, sender, senderProfile string) gen.RemoteAccess {
	if t.profileID == "" || t.profileID == senderProfile {
		return gen.RemoteAccess_REMOTE_ACCESS_OPEN
	}
	now := h.now()
	if g, ok := t.grants[sender]; ok {
		if g.profileID == t.profileID && now.Before(g.until) {
			return gen.RemoteAccess_REMOTE_ACCESS_GRANTED
		}
		delete(t.grants, sender)
	}
	if a, ok := t.asks[sender]; ok {
		if now.Sub(a.at) < remoteAskTTL {
			if a.denied {
				return gen.RemoteAccess_REMOTE_ACCESS_DENIED
			}
			return gen.RemoteAccess_REMOTE_ACCESS_PENDING
		}
		delete(t.asks, sender)
	}
	return gen.RemoteAccess_REMOTE_ACCESS_LOCKED
}

func remoteAllowed(a gen.RemoteAccess) bool {
	return a == gen.RemoteAccess_REMOTE_ACCESS_OPEN || a == gen.RemoteAccess_REMOTE_ACCESS_GRANTED
}

// visibleState is st as a phone with access a sees it: without access only
// whose profile the TV is on, nothing of what it shows.
func visibleState(st *gen.RemotePlayerState, a gen.RemoteAccess) *gen.RemotePlayerState {
	if st == nil || remoteAllowed(a) {
		return st
	}
	return &gen.RemotePlayerState{ProfileName: st.GetProfileName()}
}

func (h *remoteHub) setState(t *remoteTarget, st *gen.RemotePlayerState) {
	if st == nil {
		return
	}
	t.state = st
	t.version++
	t.notify()
}

// Poll is a TV's long poll: it records the TV as online (with its state, if
// sent) and returns the commands after afterSeq as soon as there are any, or
// none after wait (or when ctx ends).
// profileID is the TV's active profile ("" = picker).
func (h *remoteHub) Poll(ctx context.Context, deviceID, profileID, platform string, navigation bool, afterSeq int64, st *gen.RemotePlayerState, wait time.Duration) ([]*gen.RemoteCommand, int64) {
	h.startGC()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	h.mu.Lock()
	epoch := h.forgotten[deviceID]
	h.mu.Unlock()
	for {
		h.mu.Lock()
		if h.forgotten[deviceID] != epoch {
			// Forgotten (revoked, unpaired) while this poll was in flight: the
			// device is gone, so the poll must not bring it back.
			seq := h.seqs[deviceID]
			h.mu.Unlock()
			return nil, seq
		}
		t := h.target(deviceID)
		t.lastSeen = h.now()
		t.platform = platform
		t.navigation = navigation
		h.setProfile(t, profileID)
		if st != nil {
			h.setState(t, st)
			st = nil // once
		}
		cmds := h.pending(t, afterSeq)
		seq, wake := h.seqs[t.deviceID], t.wake
		h.mu.Unlock()
		if len(cmds) > 0 {
			return cmds, seq
		}
		select {
		case <-wake:
		case <-deadline.C:
			return nil, seq
		case <-ctx.Done():
			return nil, seq
		}
	}
}

// Report records a TV's state outside a poll (a change worth sending now).
// It registers a TV that is not there yet, but never one Forget dropped: a
// ReportRemoteState authenticated a moment before the revocation (its
// deviceActive entry was still fresh) would put the device back online, which
// is exactly what Poll's epoch check keeps from happening. Report is a single
// critical section, so the epoch it could read is already this one: a Forget
// record on a device with no target is the whole of the check.
func (h *remoteHub) Report(deviceID, profileID string, st *gen.RemotePlayerState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.targets[deviceID] == nil && h.forgotten[deviceID] != 0 {
		return
	}
	t := h.target(deviceID)
	t.lastSeen = h.now()
	h.setProfile(t, profileID)
	h.setState(t, st)
}

// RemoteTargetInfo is a listed TV, before the handler adds its label.
type RemoteTargetInfo struct {
	DeviceID   string
	Platform   string
	Navigation bool
	LastSeen   time.Time
	State      *gen.RemotePlayerState // as the caller may see it
	Access     gen.RemoteAccess
}

// Targets lists the TVs online, except exclude (the caller, on
// callerProfile), most recently seen first.
func (h *remoteHub) Targets(exclude, callerProfile string) []RemoteTargetInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []RemoteTargetInfo
	for id, t := range h.targets {
		if id == exclude || !h.online(t) {
			continue
		}
		a := h.access(t, exclude, callerProfile)
		out = append(out, RemoteTargetInfo{id, t.platform, t.navigation, t.lastSeen, visibleState(t.state, a), a})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// Send queues cmd for target from sender, on senderProfile. reason is ""
// when queued, else "offline", "self", "rate_limited" or "not_allowed". The
// command's seq is set here.
func (h *remoteHub) Send(sender, senderProfile, target string, cmd *gen.RemoteCommand) (reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sender == target {
		return "self"
	}
	if reason := h.allowSenderLocked(sender); reason != "" {
		return reason
	}
	t := h.targets[target]
	if t == nil || !h.online(t) {
		return "offline"
	}
	a := h.access(t, sender, senderProfile)
	if !remoteAllowed(a) {
		return "not_allowed"
	}
	if a == gen.RemoteAccess_REMOTE_ACCESS_GRANTED {
		t.grants[sender] = remoteGrant{profileID: t.profileID, until: h.now().Add(remoteGrantTTL)}
	}
	h.queueLocked(t, cmd)
	return ""
}

// allowSenderLocked applies the per-phone rate limit.
func (h *remoteHub) allowSenderLocked(sender string) (reason string) {
	now := h.now()
	s := h.senders[sender]
	if s == nil || now.Sub(s.windowStart) >= time.Second {
		s = &remoteSender{windowStart: now}
		h.senders[sender] = s
	}
	if s.count >= remoteRate {
		return "rate_limited"
	}
	s.count++
	return ""
}

func (h *remoteHub) queueLocked(t *remoteTarget, cmd *gen.RemoteCommand) {
	h.seqs[t.deviceID]++
	cmd.Seq = h.seqs[t.deviceID]
	t.queue = append(t.queue, remoteQueued{cmd: cmd, at: h.now()})
	if len(t.queue) > remoteQueueMax {
		t.queue = t.queue[len(t.queue)-remoteQueueMax:]
	}
	t.notify()
}

// RequestAccess asks target, on another profile, to let sender drive it:
// cmd (an access_request, identity filled in by the caller) goes to the TV.
// It returns the access after the call; reason as Send's.
func (h *remoteHub) RequestAccess(sender, senderProfile, target string, cmd *gen.RemoteCommand) (gen.RemoteAccess, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sender == target {
		return gen.RemoteAccess_REMOTE_ACCESS_UNSPECIFIED, "self"
	}
	t := h.targets[target]
	if t == nil || !h.online(t) {
		return gen.RemoteAccess_REMOTE_ACCESS_UNSPECIFIED, "offline"
	}
	a := h.access(t, sender, senderProfile)
	if a != gen.RemoteAccess_REMOTE_ACCESS_LOCKED {
		return a, "" // nothing to ask, already asked, or refused a moment ago
	}
	if reason := h.allowSenderLocked(sender); reason != "" {
		return a, reason
	}
	if t.asks == nil {
		t.asks = map[string]remoteAsk{}
	}
	t.asks[sender] = remoteAsk{at: h.now()}
	h.queueLocked(t, cmd)
	t.version++ // the TV's watchers see the request pending
	return gen.RemoteAccess_REMOTE_ACCESS_PENDING, ""
}

// AnswerAccess is tv's answer to from's pending request. false when there
// was no such request (expired, or never made).
func (h *remoteHub) AnswerAccess(tv, from string, allow bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.targets[tv]
	if t == nil {
		return false
	}
	ask, ok := t.asks[from]
	if !ok || ask.denied || h.now().Sub(ask.at) >= remoteAskTTL {
		return false
	}
	if allow {
		delete(t.asks, from)
		if t.grants == nil {
			t.grants = map[string]remoteGrant{}
		}
		t.grants[from] = remoteGrant{profileID: t.profileID, until: h.now().Add(remoteGrantTTL)}
	} else {
		t.asks[from] = remoteAsk{at: h.now(), denied: true}
	}
	t.version++
	t.notify()
	return true
}

// Watch is a phone's long poll on a TV's state: it answers at once when the
// state is newer than afterVersion (or afterVersion is 0), else on the next
// change, or after wait with the current state. The state is the one caller
// (on callerProfile) may see, with its access.
func (h *remoteHub) Watch(ctx context.Context, caller, callerProfile, target string, afterVersion int64, wait time.Duration) (st *gen.RemotePlayerState, version int64, online bool, access gen.RemoteAccess) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		t := h.targets[target]
		if t == nil {
			h.mu.Unlock()
			return nil, 0, false, gen.RemoteAccess_REMOTE_ACCESS_UNSPECIFIED
		}
		access = h.access(t, caller, callerProfile)
		st, version, online = visibleState(t.state, access), t.version, h.online(t)
		wake := t.wake
		h.mu.Unlock()
		if afterVersion == 0 || version > afterVersion || !online {
			return st, version, online, access
		}
		select {
		case <-wake:
		case <-deadline.C:
			return st, version, online, access
		case <-ctx.Done():
			return st, version, online, access
		}
	}
}

// Forget drops a device (unpaired or revoked): a long poll in flight ends on
// it instead of registering it again.
func (h *remoteHub) Forget(deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.targets[deviceID]; t != nil {
		t.notify()
		delete(h.targets, deviceID)
	}
	h.forgotten[deviceID]++
	delete(h.senders, deviceID)
	for _, t := range h.targets {
		delete(t.grants, deviceID)
		delete(t.asks, deviceID)
	}
}

// gc drops TVs not seen for a while and idle senders (called periodically).
func (h *remoteHub) gc() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for id, t := range h.targets {
		if now.Sub(t.lastSeen) > 10*time.Minute {
			delete(h.targets, id)
		}
	}
	for id, s := range h.senders {
		if now.Sub(s.windowStart) > time.Minute {
			delete(h.senders, id)
		}
	}
}

var remoteGCOnce sync.Once

// startGC runs gc every few minutes, from the first poll on (the global hub
// only: test hubs never start it).
func (h *remoteHub) startGC() {
	if h != RemoteHub {
		return
	}
	remoteGCOnce.Do(func() {
		go func() {
			for range time.Tick(5 * time.Minute) {
				h.gc()
			}
		}()
	})
}
