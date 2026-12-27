package pileus

import "testing"

// A version written bare, without brackets or a dash, is how music plugins
// usually write it: "Nuvole Bianche Live". It must be refused like the same
// version between brackets, not taken as a certainty.
func TestAuditLiveSuffixFalseSureMatch(t *testing.T) {
	for _, c := range []struct {
		want, title, artist string
		secs                int
	}{
		{"Nuvole Bianche", "Nuvole Bianche Live", "Ludovico Einaudi", 357},
		{"Nuvole Bianche", "Nuvole Bianche Live", "Ludovico Einaudi", 380},
		{"Nuvole Bianche", "Nuvole Bianche Live", "Ludovico Einaudi", 400},
		{"Nuvole Bianche", "Nuvole Bianche Acoustic", "Ludovico Einaudi", 357},
		{"Nuvole Bianche", "Nuvole Bianche Remix", "Ludovico Einaudi", 357},
		{"Nuvole Bianche", "Nuvole Bianche (Live)", "Ludovico Einaudi", 357}, // control
	} {
		s, sure := matchScore(importTrack{Title: c.want, Artist: c.artist, Seconds: c.secs}, c.title, c.artist, c.secs)
		if sure {
			t.Errorf("%q (%ds) taken as sure without asking: score=%.3f", c.title, c.secs, s)
		}
	}
	// The same recording on both sides is still a certainty.
	for _, c := range []struct{ want, title string }{
		{"Nuvole Bianche", "Nuvole Bianche"},
		{"Nuvole Bianche Live", "Nuvole Bianche Live"},
		{"Nuvole Bianche Live", "Nuvole Bianche (Live)"},
		{"Albachiara - Remastered 2019", "Albachiara"},
	} {
		s, sure := matchScore(importTrack{Title: c.want, Artist: "Ludovico Einaudi", Seconds: 357}, c.title, "Ludovico Einaudi", 357)
		if !sure {
			t.Errorf("%q ~ %q: score=%.3f, want sure", c.want, c.title, s)
		}
	}
}
