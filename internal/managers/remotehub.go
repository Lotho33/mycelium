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
)

type remoteQueued struct {
	cmd *gen.RemoteCommand
	at  time.Time
}

type remoteTarget struct {
	deviceID   string
	platform   string
	navigation bool
	lastSeen   time.Time
	seq        int64
	queue      []remoteQueued
	state      *gen.RemotePlayerState
	version    int64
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
}

// RemoteHub is the process-wide hub.
var RemoteHub = newRemoteHub(time.Now)

func newRemoteHub(now func() time.Time) *remoteHub {
	return &remoteHub{
		now:     now,
		targets: make(map[string]*remoteTarget),
		senders: make(map[string]*remoteSender),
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
func (h *remoteHub) Poll(ctx context.Context, deviceID, platform string, navigation bool, afterSeq int64, st *gen.RemotePlayerState, wait time.Duration) ([]*gen.RemoteCommand, int64) {
	h.startGC()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		t := h.target(deviceID)
		t.lastSeen = h.now()
		t.platform = platform
		t.navigation = navigation
		if st != nil {
			h.setState(t, st)
			st = nil // once
		}
		cmds := h.pending(t, afterSeq)
		seq, wake := t.seq, t.wake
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
func (h *remoteHub) Report(deviceID string, st *gen.RemotePlayerState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.target(deviceID)
	t.lastSeen = h.now()
	h.setState(t, st)
}

// RemoteTargetInfo is a listed TV, before the handler adds its label.
type RemoteTargetInfo struct {
	DeviceID   string
	Platform   string
	Navigation bool
	LastSeen   time.Time
	State      *gen.RemotePlayerState
}

// Targets lists the TVs online, except exclude (the caller), most recently
// seen first.
func (h *remoteHub) Targets(exclude string) []RemoteTargetInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []RemoteTargetInfo
	for id, t := range h.targets {
		if id == exclude || !h.online(t) {
			continue
		}
		out = append(out, RemoteTargetInfo{id, t.platform, t.navigation, t.lastSeen, t.state})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// Send queues cmd for target from sender. reason is "" when queued, else
// "offline", "self" or "rate_limited". The command's seq is set here.
func (h *remoteHub) Send(sender, target string, cmd *gen.RemoteCommand) (reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sender == target {
		return "self"
	}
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
	t := h.targets[target]
	if t == nil || !h.online(t) {
		return "offline"
	}
	t.seq++
	cmd.Seq = t.seq
	t.queue = append(t.queue, remoteQueued{cmd: cmd, at: now})
	if len(t.queue) > remoteQueueMax {
		t.queue = t.queue[len(t.queue)-remoteQueueMax:]
	}
	t.notify()
	return ""
}

// Watch is a phone's long poll on a TV's state: it answers at once when the
// state is newer than afterVersion (or afterVersion is 0), else on the next
// change, or after wait with the current state.
func (h *remoteHub) Watch(ctx context.Context, target string, afterVersion int64, wait time.Duration) (st *gen.RemotePlayerState, version int64, online bool) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		t := h.targets[target]
		if t == nil {
			h.mu.Unlock()
			return nil, 0, false
		}
		st, version, online = t.state, t.version, h.online(t)
		wake := t.wake
		h.mu.Unlock()
		if afterVersion == 0 || version > afterVersion || !online {
			return st, version, online
		}
		select {
		case <-wake:
		case <-deadline.C:
			return st, version, online
		case <-ctx.Done():
			return st, version, online
		}
	}
}

// Forget drops a device (unpaired or revoked).
func (h *remoteHub) Forget(deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.targets[deviceID]; t != nil {
		t.notify()
		delete(h.targets, deviceID)
	}
	delete(h.senders, deviceID)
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
