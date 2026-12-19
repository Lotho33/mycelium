package pileus

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeDeviceLabel(t *testing.T) {
	cases := []struct{ in, want string }{
		{"  TV salotto  ", "TV salotto"},
		{"", ""},
		{"a\tb\nc\rd", "abcd"},
		{"normal name", "normal name"},
	}
	for _, c := range cases {
		if got := sanitizeDeviceLabel(c.in); got != c.want {
			t.Errorf("sanitizeDeviceLabel(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	// capped (approximately, by byte length — the check runs after WriteRune
	// so a multi-byte rune can push it a few bytes over) and always valid UTF-8.
	long := ""
	for i := 0; i < 100; i++ {
		long += "à" // 2-byte UTF-8 rune
	}
	got := sanitizeDeviceLabel(long)
	if len(got) > 70 {
		t.Errorf("sanitizeDeviceLabel didn't cap: %d bytes", len(got))
	}
	if !utf8.ValidString(got) {
		t.Errorf("sanitizeDeviceLabel produced invalid UTF-8: %q", got)
	}
}

// The cap must be strict: the result is never more than 64 bytes even when
// multi-byte runes straddle the boundary (e.g. 63 ASCII chars + a 4-byte rune
// would reach 67 if the length check ran only after WriteRune).
func TestSanitizeDeviceLabelStrict64ByteCap(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"ascii-then-4-byte-rune", strings.Repeat("a", 63) + "😀"},
		{"ascii-then-2-byte-rune", strings.Repeat("a", 63) + "à"},
		{"two-byte-runes-straddling", strings.Repeat("à", 31) + "a" + strings.Repeat("à", 31)},
		{"four-byte-runes-straddling", strings.Repeat("😀", 15) + "a" + strings.Repeat("😀", 15)},
	}
	for _, c := range cases {
		got := sanitizeDeviceLabel(c.in)
		if len(got) > 64 {
			t.Errorf("%s: sanitizeDeviceLabel produced %d bytes (> 64): %q", c.name, len(got), got)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: sanitizeDeviceLabel produced invalid UTF-8: %q", c.name, got)
		}
	}
}
