package backup

import (
	"bytes"
	"io"
	"math/rand"
	"runtime"
	"testing"
)

// A backup of up to MaxBackupUpload (2 GiB) is cut into 1 MiB chunks, and
// encryptStream/decryptStream used to allocate a fresh destination (and nonce
// and additional data) for every chunk: ~1 MiB of garbage per chunk, on the
// same process that serves the HLS streams. The chunk buffers must be reused.
func TestCryptReusesChunkBuffers(t *testing.T) {
	payload := make([]byte, 32<<20)
	rand.New(rand.NewSource(1)).Read(payload)

	var base runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&base)
	if _, err := deriveAEAD("segreta", make([]byte, saltLen)); err != nil {
		t.Fatal(err)
	}
	var scryptOnly runtime.MemStats
	runtime.ReadMemStats(&scryptOnly)
	scryptAlloc := scryptOnly.TotalAlloc - base.TotalAlloc

	var cur, after runtime.MemStats
	runtime.ReadMemStats(&cur)
	if err := encryptStream(io.Discard, bytes.NewReader(payload), "segreta"); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	encAlloc := after.TotalAlloc - cur.TotalAlloc - scryptAlloc
	// Beyond scrypt the stream holds the two chunk buffers and the read-ahead
	// buffer, allocated once: a per-chunk destination would add 32 MiB here.
	if encAlloc > 8<<20 {
		t.Errorf("encryptStream allocated %d MiB beyond scrypt and its own buffers for a %d MiB payload", encAlloc>>20, len(payload)>>20)
	}

	sealed := &bytes.Buffer{}
	if err := encryptStream(sealed, bytes.NewReader(payload), "segreta"); err != nil {
		t.Fatal(err)
	}

	runtime.ReadMemStats(&cur)
	if err := decryptStream(io.Discard, bytes.NewReader(sealed.Bytes()[len(encMagic):]), "segreta"); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	decAlloc := after.TotalAlloc - cur.TotalAlloc - scryptAlloc
	if decAlloc > 8<<20 {
		t.Errorf("decryptStream allocated %d MiB beyond scrypt and its own buffer for a %d MiB payload", decAlloc>>20, len(payload)>>20)
	}

	// The round trip still reproduces the payload byte for byte.
	out := &bytes.Buffer{}
	if err := decryptStream(out, bytes.NewReader(sealed.Bytes()[len(encMagic):]), "segreta"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Errorf("round trip changed the payload: got %d bytes, want %d", out.Len(), len(payload))
	}
}
