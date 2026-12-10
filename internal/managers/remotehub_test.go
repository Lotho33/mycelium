package managers

import (
	"context"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func action(a gen.RemoteAction) *gen.RemoteCommand {
	return &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Action{Action: a}}
}

func TestRemoteOfflineUntilPolled(t *testing.T) {
	h := newRemoteHub(time.Now)
	if r := h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_PAUSE)); r != "offline" {
		t.Fatalf("send to unknown TV = %q, want offline", r)
	}
	h.Poll(context.Background(), "tv", "androidtv", true, 0, nil, time.Millisecond)
	if r := h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_PAUSE)); r != "" {
		t.Fatalf("send after poll = %q, want queued", r)
	}
	if r := h.Send("tv", "tv", action(gen.RemoteAction_REMOTE_PAUSE)); r != "self" {
		t.Fatalf("send to itself = %q", r)
	}
}

func TestRemotePollWakesOnCommand(t *testing.T) {
	h := newRemoteHub(time.Now)
	h.Poll(context.Background(), "tv", "vega", false, 0, nil, time.Millisecond)
	done := make(chan []*gen.RemoteCommand)
	go func() {
		cmds, _ := h.Poll(context.Background(), "tv", "vega", false, 0, nil, 5*time.Second)
		done <- cmds
	}()
	time.Sleep(20 * time.Millisecond)
	h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_TOGGLE))
	select {
	case cmds := <-done:
		if len(cmds) != 1 || cmds[0].Seq != 1 {
			t.Fatalf("got %v", cmds)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poll didn't wake on the command")
	}
	// Handled: a poll after seq 1 doesn't get it again.
	cmds, seq := h.Poll(context.Background(), "tv", "vega", false, 1, nil, time.Millisecond)
	if len(cmds) != 0 || seq != 1 {
		t.Fatalf("after ack: %v seq %d", cmds, seq)
	}
}

func TestRemoteExpiryAndPresence(t *testing.T) {
	c := &fakeClock{time.Unix(1000, 0)}
	h := newRemoteHub(c.now)
	h.Poll(context.Background(), "tv", "androidtv", true, 0, nil, time.Millisecond)
	h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_PLAY))
	c.t = c.t.Add(remoteCommandTTL + time.Second)
	if cmds, _ := h.Poll(context.Background(), "tv", "androidtv", true, 0, nil, time.Millisecond); len(cmds) != 0 {
		t.Fatalf("an expired command was delivered: %v", cmds)
	}
	if got := h.Targets("phone"); len(got) != 1 || got[0].Platform != "androidtv" || !got[0].Navigation {
		t.Fatalf("targets = %+v", got)
	}
	if got := h.Targets("tv"); len(got) != 0 {
		t.Fatalf("the caller listed itself: %+v", got)
	}
	c.t = c.t.Add(RemoteOnlineTTL)
	if got := h.Targets("phone"); len(got) != 0 {
		t.Fatalf("a silent TV still listed: %+v", got)
	}
}

func TestRemoteRateLimit(t *testing.T) {
	c := &fakeClock{time.Unix(1000, 0)}
	h := newRemoteHub(c.now)
	h.Poll(context.Background(), "tv", "vega", false, 0, nil, time.Millisecond)
	for i := 0; i < remoteRate; i++ {
		if r := h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_TOGGLE)); r != "" {
			t.Fatalf("send %d: %q", i, r)
		}
	}
	if r := h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_TOGGLE)); r != "rate_limited" {
		t.Fatalf("over the rate: %q", r)
	}
	c.t = c.t.Add(time.Second)
	if r := h.Send("phone", "tv", action(gen.RemoteAction_REMOTE_TOGGLE)); r != "" {
		t.Fatalf("next second: %q", r)
	}
}

func TestRemoteWatchState(t *testing.T) {
	h := newRemoteHub(time.Now)
	h.Poll(context.Background(), "tv", "vega", false, 0,
		&gen.RemotePlayerState{Phase: gen.RemotePlayerState_PLAYING, Title: "A"}, time.Millisecond)
	st, v, online := h.Watch(context.Background(), "tv", 0, time.Second)
	if st.GetTitle() != "A" || v != 1 || !online {
		t.Fatalf("watch at once: %v %d %v", st, v, online)
	}
	done := make(chan string)
	go func() {
		st, _, _ := h.Watch(context.Background(), "tv", v, 5*time.Second)
		done <- st.GetTitle()
	}()
	time.Sleep(20 * time.Millisecond)
	h.Report("tv", &gen.RemotePlayerState{Phase: gen.RemotePlayerState_PAUSED, Title: "B"})
	select {
	case title := <-done:
		if title != "B" {
			t.Fatalf("woke with %q", title)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch didn't wake on the new state")
	}
	h.Forget("tv")
	if _, _, online := h.Watch(context.Background(), "tv", 0, time.Millisecond); online {
		t.Fatal("a forgotten TV is online")
	}
}
