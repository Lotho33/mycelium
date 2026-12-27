package engine

import (
	"context"
	"strings"
	"testing"
)

// get_streams orders its sources by what the device plays: merged with the
// other reads it ran without the device, and a TV with no Opus got Opus first.
func TestCoalescedReadKeepsTheDevice(t *testing.T) {
	dir := writeTestPlugin(t,
		"id: t.device\nname: T\ndirect_egress: true\npool_size: 1\nentrypoints:\n  streams: get_streams\n",
		`function get_streams(args)
  local c = mycelium.context.client_caps()
  return { { id = (c and c.audio or "?") .. "/" .. tostring(mycelium.context.client_remote()) } }
end`)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	ask := func(ctx context.Context) string {
		t.Helper()
		b, err := m.CallEntrypointJSONCtx(ctx, "t.device", EPGetStreams, map[string]any{"media_id": "x"}, "p")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	bg := context.Background()
	tv := WithClientCaps(bg, ParseClientCaps("hdr=0;a=aac,mp3"))
	phone := WithClientRemote(WithClientCaps(bg, ParseClientCaps("hdr=0;a=aac,opus")), true)
	for want, ctx := range map[string]context.Context{"aac,mp3/false": tv, "aac,opus/true": phone, "?/false": bg} {
		if got := ask(ctx); !strings.Contains(got, want) {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
