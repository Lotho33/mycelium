package pileus

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/proto"

	"mycelium/internal/managers"
)

// Text and plot are capped by byte count. A cap that lands inside a rune
// (accents, emoji) leaves a string proto3 refuses to serialize, so the command
// never reaches the TV: the cut has to stop at a rune boundary.
func TestRemoteTruncationKeepsUTF8(t *testing.T) {
	text := strings.Repeat("a", 255) + "é"  // 257 bytes: byte 256 splits "é"
	plot := strings.Repeat("a", 8191) + "😀" // 8195 bytes: byte 8192 splits the emoji

	t.Run("text", func(t *testing.T) {
		got := relayedText(t, text)
		if len(got) > 256 {
			t.Errorf("text is %d bytes, want at most 256", len(got))
		}
		if !utf8.ValidString(got) {
			t.Errorf("text is not valid UTF-8: %q", got)
		}
	})

	t.Run("plot", func(t *testing.T) {
		p := &gen.RemotePlay{PluginId: "au", StreamId: "ep::1", Plot: plot}
		if !validRemotePlay(p) {
			t.Fatal("a valid play was refused")
		}
		if len(p.Plot) > 8192 {
			t.Errorf("plot is %d bytes, want at most 8192", len(p.Plot))
		}
		if !utf8.ValidString(p.Plot) {
			t.Errorf("plot is not valid UTF-8, ends in % x", lastBytes(p.Plot, 8))
		}
		if _, err := proto.Marshal(p); err != nil {
			t.Errorf("the TV cannot receive the play command: %v", err)
		}
	})
}

// relayedText sends a text command as a home-network phone and returns what the
// TV would read out of the command it was handed on the wire.
func relayedText(t *testing.T, text string) string {
	t.Helper()
	ctx := context.WithValue(context.Background(), ctxKeyDeviceID{}, "phone")
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-http-host", "mycelium.local"))
	ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("192.168.1.50"), Port: 40000}})
	if !remoteTrusted(ctx) {
		t.Fatal("the test phone is not trusted: it would never reach the truncation")
	}

	// The hub is process-wide: start from a TV with no queued commands, and
	// leave none behind (go test -count=2 runs this twice in one process).
	managers.RemoteHub.Forget("tv")
	t.Cleanup(func() { managers.RemoteHub.Forget("tv") })

	// A TV polling on the picker profile, so any phone on the network may drive it.
	managers.RemoteHub.Poll(ctx, "tv", "", "androidtv", true, 0, nil, time.Millisecond)

	h := &MediaHandler{}
	resp, err := h.SendRemoteCommand(ctx, &gen.SendRemoteCommandRequest{
		TargetDeviceId: "tv",
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Text{Text: text}},
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if reason := resp.GetReason(); reason != "" {
		t.Fatalf("command refused: %s", reason)
	}

	cmds, _ := managers.RemoteHub.Poll(ctx, "tv", "", "androidtv", true, 0, nil, time.Millisecond)
	if len(cmds) != 1 {
		t.Fatalf("the TV was handed %d commands, want 1", len(cmds))
	}
	if _, err := proto.Marshal(cmds[0]); err != nil {
		t.Fatalf("the TV cannot receive the command: %v", err)
	}
	return cmds[0].GetCmd().(*gen.RemoteCommand_Text).Text
}

func lastBytes(s string, n int) []byte {
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return []byte(s)
}
