package pileus

import "testing"

func TestRemoteDefaultLabelPlatforms(t *testing.T) {
	for platform, want := range map[string]string{
		"androidtv": "Android TV",
		"vega":      "Fire TV",
		"tizen":     "Samsung TV",
		"unknown":   "TV",
	} {
		if got := remoteDefaultLabel(platform); got != want {
			t.Errorf("remoteDefaultLabel(%q) = %q, want %q", platform, got, want)
		}
	}
}
