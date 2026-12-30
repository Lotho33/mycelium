package managers

import (
	"context"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// Regression: the wake Forget sends to end a long poll is what brought the
// device back. A TV revoked (or unpaired) while its poll is in flight stayed
// online: the poll woke, recreated the target with a fresh lastSeen, and the
// other profiles could list it and drive it again.
func TestForgetNotUndoneByInFlightPoll(t *testing.T) {
	h := newRemoteHub(time.Now)
	online := func() bool { return len(h.Targets("phone", "")) > 0 }

	pollDone := make(chan []*gen.RemoteCommand, 1)
	go func() {
		cmds, _ := h.Poll(context.Background(), "tv", "", "vega", false, 0, nil, RemotePollWait)
		pollDone <- cmds
	}()

	// The poll registers the TV before it waits on its wake: wait for that, so
	// the Forget below certainly lands on a poll in flight.
	for i := 0; !online() && i < 200; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if !online() {
		t.Fatal("the in-flight poll never brought the TV online")
	}

	h.Forget("tv")

	// The poll reacts to the wake: it ends, or (without the fix) it recreates
	// the target and keeps polling.
	ended := false
	for i := 0; !ended && !online(); i++ {
		select {
		case <-pollDone:
			ended = true
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !ended && !online() {
		t.Fatal("the poll never reacted to Forget")
	}
	if online() {
		t.Fatalf("the forgotten TV is online again: %+v", h.Targets("phone", ""))
	}
	if r := h.Send("phone", "", "tv", action(gen.RemoteAction_REMOTE_PAUSE)); r != "offline" {
		t.Fatalf("the forgotten TV still gets commands: %q", r)
	}
}
