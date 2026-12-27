// Device pairing with a short-lived rotating code generated from the admin
// dashboard and typed once into the client: short (typeable on a TV
// remote), single-use, expiring in minutes, and unrelated to the admin
// password.
package pileus

import (
	"crypto/rand"
	"crypto/subtle"
	"os"
	"strings"
	"sync"
	"time"

	"mycelium/internal/managers"
)

// codeAlphabet excludes ambiguous characters (0/O, 1/I/L).
const codeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

const (
	pairingCodeLen = 6
	pairingTTL     = 5 * time.Minute
	// pairingMaxTries wrong attempts burn a code. The per-IP limiter already
	// bounds guessing (31^6 codes, 5 minutes); the cap is a backstop, high
	// enough that a stray LAN client can't burn the admin's code at will.
	pairingMaxTries = 50
)

type pairingState struct {
	code      string
	expiresAt time.Time
	used      bool
	tries     int
	deviceID  string
}

var (
	pairingMu      sync.Mutex
	currentPairing *pairingState
)

// GeneratePairingCode mints a new code, replacing any pending one (one code
// at a time). Dashboard only.
func GeneratePairingCode() (code string, expiresAt time.Time) {
	code = randomCode(pairingCodeLen)
	expiresAt = time.Now().Add(pairingTTL)
	pairingMu.Lock()
	currentPairing = &pairingState{code: code, expiresAt: expiresAt}
	pairingMu.Unlock()
	return code, expiresAt
}

// ResetPairing drops the pending code (factory reset): with every device and
// profile gone, a code minted before the wipe must not stay usable.
func ResetPairing() {
	pairingMu.Lock()
	currentPairing = nil
	pairingMu.Unlock()
}

// PairingStatus reports the pending code's state for the dashboard (active,
// expiry, consumed) without revealing the code. active=false once expired.
func PairingStatus() (active bool, expiresAt time.Time, used bool, deviceID string) {
	pairingMu.Lock()
	defer pairingMu.Unlock()
	if currentPairing == nil {
		return false, time.Time{}, false, ""
	}
	if !currentPairing.used && time.Now().After(currentPairing.expiresAt) {
		return false, currentPairing.expiresAt, false, ""
	}
	return true, currentPairing.expiresAt, currentPairing.used, currentPairing.deviceID
}

// staticPairingMinLen is the shortest MYCELIUM_STATIC_PAIRING_CODE accepted:
// the code never expires, so it must resist guessing on its own.
const staticPairingMinLen = 10

// StaticPairingCode returns the reusable pairing code set with
// MYCELIUM_STATIC_PAIRING_CODE (for public demo or review instances), or ""
// when unset or shorter than staticPairingMinLen.
func StaticPairingCode() string {
	c := strings.ToUpper(strings.TrimSpace(os.Getenv("MYCELIUM_STATIC_PAIRING_CODE")))
	if len(c) < staticPairingMinLen {
		return ""
	}
	return c
}

// VerifyPairingCode checks candidate against the static code, if any, then
// the pending one. A match on the pending code burns it; pairingMaxTries
// wrong guesses burn it too. The static code is never burned: guessing it is
// bounded by the per-IP pairing limiter.
func VerifyPairingCode(candidate, deviceID string) bool {
	c := strings.ToUpper(strings.TrimSpace(candidate))
	if static := StaticPairingCode(); static != "" {
		if subtle.ConstantTimeCompare([]byte(c), []byte(static)) == 1 {
			return true
		}
	}
	// An invite's code (managers/invites.go): valid for days, several
	// devices of the same person.
	if managers.DB != nil && managers.DB.UseInvite(c, deviceID) {
		return true
	}
	pairingMu.Lock()
	defer pairingMu.Unlock()
	p := currentPairing
	if p == nil || p.used || time.Now().After(p.expiresAt) {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(c), []byte(p.code)) != 1 {
		p.tries++
		if p.tries >= pairingMaxTries {
			currentPairing = nil
		}
		return false
	}
	p.used = true
	p.deviceID = deviceID
	return true
}

// InviteCodeLen: an invite's code is longer than a dashboard one (it stays
// valid for days), still typeable on a remote.
const InviteCodeLen = 10

// NewInviteCode returns a fresh code for an invite (managers/invites.go).
func NewInviteCode() string { return randomCode(InviteCodeLen) }

func randomCode(n int) string {
	// Rejection sampling: v%len(codeAlphabet) is biased when 256 isn't a
	// multiple of len(codeAlphabet) (256%31=8 here, so the first 8 characters
	// come out ~12.5% more often). Bytes in the tail [limit, 256) are
	// discarded instead of wrapped; crypto/rand is read in blocks because a
	// block can still fall short of n accepted bytes.
	limit := 256 - 256%len(codeAlphabet)
	block := make([]byte, 32)
	out := make([]byte, 0, n)
	for len(out) < n {
		if _, err := rand.Read(block); err != nil {
			// Only fails with a broken OS entropy source.
			panic("pileus: crypto/rand unavailable: " + err.Error())
		}
		for _, v := range block {
			if int(v) < limit {
				out = append(out, codeAlphabet[int(v)%len(codeAlphabet)])
				if len(out) == n {
					break
				}
			}
		}
	}
	return string(out)
}
