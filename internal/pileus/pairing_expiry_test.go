package pileus

import (
	"testing"
	"time"
)

// Expiry is tested here rather than in internal/api because pairingTTL is
// unexported: this package can assert the exact window without hand-copying
// the production constant, and can reach currentPairing to age a code past
// its expiry. The api-level tests only check that a minted code carries a
// future expires_at.

// TestPairingMintSetsTTLWindow: GeneratePairingCode expires a fresh code
// exactly pairingTTL after minting.
func TestPairingMintSetsTTLWindow(t *testing.T) {
	t.Setenv("MYCELIUM_STATIC_PAIRING_CODE", "")
	before := time.Now()
	_, expiresAt := GeneratePairingCode()
	after := time.Now()
	if expiresAt.Before(before.Add(pairingTTL)) || expiresAt.After(after.Add(pairingTTL)) {
		t.Fatalf("expiresAt %v outside [%v, %v] (mint window + %v)",
			expiresAt, before.Add(pairingTTL), after.Add(pairingTTL), pairingTTL)
	}
}

// TestPairingExpiredCodeRejected: once expiresAt has passed, the dashboard
// sees no active pairing (the expiry itself is still reported) and the stale
// code is refused. The mint endpoint has no TTL knob, so this is the only
// place the "expired" state can be exercised.
func TestPairingExpiredCodeRejected(t *testing.T) {
	t.Setenv("MYCELIUM_STATIC_PAIRING_CODE", "")
	code, _ := GeneratePairingCode()
	expiredAt := time.Now().Add(-time.Second)
	pairingMu.Lock()
	currentPairing.expiresAt = expiredAt
	pairingMu.Unlock()

	active, exp, used, deviceID := PairingStatus()
	if active || used || deviceID != "" {
		t.Fatalf("status past expiry: active=%v used=%v deviceID=%q, want all inactive",
			active, used, deviceID)
	}
	if !exp.Equal(expiredAt) {
		t.Fatalf("status expiresAt = %v, want %v", exp, expiredAt)
	}
	if VerifyPairingCode(code, "device-1") {
		t.Fatal("VerifyPairingCode: expired code accepted")
	}
}
