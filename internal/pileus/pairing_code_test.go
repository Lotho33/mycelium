package pileus

import (
	"strings"
	"testing"
)

func TestRandomCodeLengthAndAlphabet(t *testing.T) {
	for _, n := range []int{0, 1, pairingCodeLen, InviteCodeLen, 13, 100} {
		code := randomCode(n)
		if len(code) != n {
			t.Fatalf("randomCode(%d): length = %d, want %d", n, len(code), n)
		}
		for i := 0; i < len(code); i++ {
			if strings.IndexByte(codeAlphabet, code[i]) < 0 {
				t.Fatalf("randomCode(%d): character %q at position %d is outside %q", n, code[i], i, codeAlphabet)
			}
		}
	}
}

func TestRandomCodeFirstCharactersUniform(t *testing.T) {
	// The modular bias this guards against: 256 % 31 = 8, so v%len(alphabet)
	// maps 9 byte values onto each of the first 8 characters but only 8 onto
	// the rest, giving those 8 characters ~28.1% of the output instead of
	// 8/31 ≈ 25.8%. Rejection sampling must keep the share at 8/31.
	biased := 256 % len(codeAlphabet)
	want := float64(biased) / float64(len(codeAlphabet))

	const total = 600000
	code := randomCode(total)
	count := 0
	for i := 0; i < len(code); i++ {
		if strings.IndexByte(codeAlphabet[:biased], code[i]) >= 0 {
			count++
		}
	}
	share := float64(count) / float64(len(code))
	if d := share - want; d > 0.005 || d < -0.005 {
		t.Fatalf("share of first %d alphabet characters = %.4f, want %.4f within 0.005 (the biased mapping would give ~0.281)", biased, share, want)
	}
}
