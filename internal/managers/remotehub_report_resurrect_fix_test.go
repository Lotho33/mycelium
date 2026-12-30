package managers

import (
	"context"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// Regression: Report recreated the target it had just dropped. A
// ReportRemoteState whose auth check passed a moment before a revocation (its
// deviceActive entry was still fresh) landed after Forget and brought the
// revoked TV back: listed as online for RemoteOnlineTTL, and the phones queued
// commands it never picks up. A Forget record on a device with no target is
// what Report must refuse; a TV never forgotten is still registered by its
// first Report.
func TestReportDoesNotResurrectForgottenDevice(t *testing.T) {
	c := &fakeClock{t: time.Unix(1_000_000, 0)}
	h := newRemoteHub(c.now)
	h.Poll(context.Background(), "tv", "", "vega", false, 0, nil, time.Millisecond)

	// Control: on a target that exists, Report still records what the TV shows.
	h.Report("tv", "", &gen.RemotePlayerState{Phase: gen.RemotePlayerState_PLAYING, Title: "A"})
	if got := h.Targets("phone", ""); len(got) != 1 || got[0].State.GetTitle() != "A" {
		t.Fatalf("Report on the live TV: %+v", got)
	}

	// Control: a TV never forgotten is still registered by its first Report.
	h.Report("tv-new", "", &gen.RemotePlayerState{Phase: gen.RemotePlayerState_PLAYING, Title: "C"})
	if got := h.Targets("phone", ""); len(got) != 2 {
		t.Fatalf("a first Report registered nothing: %+v", got)
	}

	h.Forget("tv")
	// The Report of the RPC authenticated just before the revocation.
	h.Report("tv", "", &gen.RemotePlayerState{Phase: gen.RemotePlayerState_PAUSED, Title: "B"})

	for _, got := range h.Targets("phone", "") {
		if got.DeviceID == "tv" {
			t.Fatalf("the forgotten TV is listed again: %+v", got)
		}
	}
	if _, _, online, _ := h.Watch(context.Background(), "phone", "", "tv", 0, time.Millisecond); online {
		t.Fatal("the forgotten TV is online again")
	}
	if r := h.Send("phone", "", "tv", action(gen.RemoteAction_REMOTE_PAUSE)); r != "offline" {
		t.Fatalf("the forgotten TV still gets commands: %q", r)
	}
}
