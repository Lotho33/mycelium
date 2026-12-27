package engine

import (
	"context"
	"strconv"
	"strings"
)

// Where the device that started a plugin call is: at home, or outside on
// the tailnet (it reached the server through its tailnet address). The
// Pileus server marks the context of every request; plugins read it with
// mycelium.context.client_remote(), e.g. to hand out an address the device
// can reach from outside, or a lighter stream.

type clientRemoteKey struct{}

// WithClientRemote marks ctx as coming from a device outside home.
func WithClientRemote(ctx context.Context, remote bool) context.Context {
	return context.WithValue(ctx, clientRemoteKey{}, remote)
}

// ClientRemote reports whether ctx comes from a device outside home. A call
// with no device behind it (a scheduled task) is not remote.
func ClientRemote(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(clientRemoteKey{}).(bool)
	return v
}

// ClientCaps is what the device behind a call says it can play, from the
// x-client-caps header Pileus sends ("hdr=1;hevc=1;h=2160;a=aac,ac3"). Known is false
// when the device said nothing (older apps): the plugin then has to guess.
type ClientCaps struct {
	Known     bool
	HDR       bool // the screen shows HDR10
	HEVC      bool // hardware HEVC Main10 decoding
	MaxHeight int  // the tallest picture worth sending (the screen's), 0 = unknown
	// Audio: the audio codecs it decodes ("aac,ac3,eac3"), "" = not said.
	Audio string
}

// String is a stable form for cache keys ("" when unknown).
func (c ClientCaps) String() string {
	if !c.Known {
		return ""
	}
	b := map[bool]string{true: "1", false: "0"}
	s := "hdr=" + b[c.HDR] + ";hevc=" + b[c.HEVC] + ";h=" + strconv.Itoa(c.MaxHeight)
	if c.Audio != "" {
		s += ";a=" + c.Audio
	}
	return s
}

// audioList keeps a comma-separated list of codec names: lowercase letters,
// digits and '-', at most 8 names of 16 characters.
func audioList(v string) string {
	var out []string
	for _, name := range strings.Split(strings.ToLower(v), ",") {
		name = strings.TrimSpace(name)
		if name == "" || len(name) > 16 || len(out) >= 8 {
			continue
		}
		ok := true
		for _, r := range name {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, name)
		}
	}
	return strings.Join(out, ",")
}

// ParseClientCaps reads an x-client-caps value; unknown keys are ignored, an
// empty or unreadable value gives Known=false.
func ParseClientCaps(s string) ClientCaps {
	var c ClientCaps
	for _, part := range strings.Split(s, ";") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "hdr":
			c.HDR, c.Known = v == "1", true
		case "hevc":
			c.HEVC, c.Known = v == "1", true
		case "a":
			if a := audioList(v); a != "" {
				c.Audio, c.Known = a, true
			}
		case "h":
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 10000 {
				c.MaxHeight, c.Known = n, true
			}
		}
	}
	return c
}

type clientCapsKey struct{}

// WithClientCaps attaches what the device can play to ctx.
func WithClientCaps(ctx context.Context, c ClientCaps) context.Context {
	return context.WithValue(ctx, clientCapsKey{}, c)
}

// ClientCapsFrom returns what the device behind ctx can play (Known=false
// when it said nothing, or for calls with no device).
func ClientCapsFrom(ctx context.Context) ClientCaps {
	if ctx == nil {
		return ClientCaps{}
	}
	c, _ := ctx.Value(clientCapsKey{}).(ClientCaps)
	return c
}
