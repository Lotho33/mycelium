package core

import (
	"strings"
	"testing"
)

// Regression: a malformed #EXT-X-MEDIA-SEQUENCE must not let the sealed
// playlist pass through as if it were in clear — the ParseUint error has to
// surface instead of silently sealing nothing.
func TestUnsealPlaylistMalformedMediaSequence(t *testing.T) {
	key := []byte("0123456789abcdef")
	segs := []string{
		"https://cdn.example/a~tplv.image?x=1&sig=abc",
		"https://cdn.example/b~tplv.image?x=2&sig=def",
	}
	base := func(tag string) string {
		pl := "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXT-X-MEDIA-SEQUENCE:" + tag + "\n"
		for i, s := range segs {
			pl += "#EXTINF:5.000,\n" + seal(t, key, 100+uint64(i), s) + "\n"
		}
		return pl
	}

	// Sanity: the same content with a valid tag decrypts.
	out, ok, err := UnsealPlaylist([]byte(base("100")), key, sealRule)
	if err != nil || !ok {
		t.Fatalf("valid tag: ok=%v err=%v", ok, err)
	}
	for _, s := range segs {
		if !strings.Contains(string(out), "\n"+s+"\n") {
			t.Errorf("missing %s in\n%s", s, out)
		}
	}

	// Malformed tags must error, not pass the ciphertext through silently.
	for _, tag := range []string{" abc", "99999999999999999999999999", "", "-1"} {
		pl := base(tag)
		got, ok, err := UnsealPlaylist([]byte(pl), key, sealRule)
		if err == nil {
			t.Errorf("tag %q: silent passthrough (ok=%v), want an error", tag, ok)
		}
		if ok {
			t.Errorf("tag %q: changed=%v, want false", tag, ok)
		}
		if string(got) != pl {
			t.Errorf("tag %q: content must stay unchanged on error", tag)
		}
	}
}
