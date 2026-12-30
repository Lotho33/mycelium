package core

import (
	"testing"
)

// The store is shared by every device and session, so InlineSubtitle must not
// hand out the cached buffer itself: a caller that normalizes the bytes in
// place (BOM strip, \r\n → \n, trimming) would corrupt them for the others.
func TestInlineSubtitle_GetDoesNotAliasTheStore(t *testing.T) {
	const want = "WEBVTT\n\nCiao\n"
	u, ok := PutInlineSubtitle([]byte(want))
	if !ok {
		t.Fatal("put failed")
	}
	got, ok := InlineSubtitle(u)
	if !ok || string(got) != want {
		t.Fatalf("get = %q %v", got, ok)
	}
	got[0] = 'X' // in-place write on the buffer we were handed
	if again, ok := InlineSubtitle(u); !ok || string(again) != want {
		t.Fatalf("cache corrupted by a caller's write: %q", again)
	}
}
