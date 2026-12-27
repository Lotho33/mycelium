package managers

import (
	"context"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// A TV that gc or Forget drops from the hub keeps its cursor when it polls
// again: the commands numbered after that cursor must reach it, not be
// discarded as "already handled" while Send still reports success.
func TestRemoteCommandsNotDroppedAfterTargetForget(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	h := newRemoteHub(c.now)

	// A normal session: five commands delivered, the TV's cursor is 5.
	h.Poll(context.Background(), "tv", "", "vega", false, 0, nil, time.Millisecond)
	for i := 0; i < 5; i++ {
		if r := h.Send("phone", "", "tv", action(gen.RemoteAction_REMOTE_TOGGLE)); r != "" {
			t.Fatalf("send %d: %q", i, r)
		}
		cmds, seq := h.Poll(context.Background(), "tv", "", "vega", false, int64(i), nil, time.Millisecond)
		if len(cmds) != 1 || cmds[0].Seq != int64(i+1) || seq != int64(i+1) {
			t.Fatalf("session poll %d: %v seq %d", i, cmds, seq)
		}
	}

	// The TV is gone past gc's horizon, then comes back with its cursor.
	c.t = c.t.Add(11 * time.Minute)
	h.gc()
	h.Poll(context.Background(), "tv", "", "vega", false, 5, nil, time.Millisecond)
	for i := 0; i < 4; i++ {
		if r := h.Send("phone", "", "tv", action(gen.RemoteAction_REMOTE_PLAY)); r != "" {
			t.Fatalf("send after the TV came back: %q", r)
		}
	}
	if cmds, _ := h.Poll(context.Background(), "tv", "", "vega", false, 5, nil, time.Millisecond); len(cmds) != 4 {
		t.Fatalf("after gc the TV got %d commands, want 4", len(cmds))
	}

	// Same when the hub forgets the device while it is still polling.
	h.Forget("tv")
	h.Poll(context.Background(), "tv", "", "vega", false, 9, nil, time.Millisecond)
	for i := 0; i < 4; i++ {
		if r := h.Send("phone", "", "tv", action(gen.RemoteAction_REMOTE_PLAY)); r != "" {
			t.Fatalf("send after Forget: %q", r)
		}
	}
	if cmds, _ := h.Poll(context.Background(), "tv", "", "vega", false, 9, nil, time.Millisecond); len(cmds) != 4 {
		t.Fatalf("after Forget the TV got %d commands, want 4", len(cmds))
	}
}
