package engine

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"
)

// aesCBCFixture builds a base64 ciphertext (PKCS#7-padded AES-128-CBC) plus
// the matching key and IV hex strings.
func aesCBCFixture(t *testing.T, plaintext string) (ctB64, keyHex, ivHex string) {
	t.Helper()
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	iv := make([]byte, aes.BlockSize)
	for i := range iv {
		iv[i] = byte(i + 17)
	}
	pad := aes.BlockSize - len(plaintext)%aes.BlockSize
	block := make([]byte, 0, len(plaintext)+pad)
	block = append(block, plaintext...)
	block = append(block, bytes.Repeat([]byte{byte(pad)}, pad)...)
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ct := make([]byte, len(block))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, block)
	return base64.StdEncoding.EncodeToString(ct), hex.EncodeToString(key), hex.EncodeToString(iv)
}

const aesIVProbeLua = `function probe(args)
   local pt, err = mycelium.crypto.aes_decrypt(args.ct, args.key, args.iv)
   return { got = pt, err = err or "" }
 end`

// aes_decrypt must reject a wrong-length IV with (nil, "iv length N, want
// 16") instead of panicking inside cipher.NewCBCDecrypter.
func TestSDKCryptoAESDecryptRejectsBadIVLength(t *testing.T) {
	ct, keyHex, ivHex := aesCBCFixture(t, "hello mycelium!!!")
	dir := writeTestPlugin(t,
		"id: t.aesiv\nname: T\ndirect_egress: true\npool_size: 1\nentrypoints:\n  probe: probe\n",
		aesIVProbeLua)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	raw, err := m.CallEntrypointJSON("t.aesiv", "probe", map[string]any{
		"ct":  ct,
		"key": keyHex,
		"iv":  ivHex[:16], // 8 bytes, not 16
	}, "")
	if err != nil {
		t.Fatalf("aes_decrypt with an 8-byte IV returned a call error (panic?) instead of a Lua error: %v", err)
	}
	var out struct {
		Got *string `json:"got"`
		Err string  `json:"err"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	if out.Got != nil {
		t.Fatalf("expected nil plaintext, got %q", *out.Got)
	}
	if want := "iv length 8, want 16"; out.Err != want {
		t.Fatalf("err = %q, want %q", out.Err, want)
	}
}

// A valid 16-byte IV still decrypts (control case for the fix above).
func TestSDKCryptoAESDecryptValidIV(t *testing.T) {
	ct, keyHex, ivHex := aesCBCFixture(t, "hello mycelium!!!")
	dir := writeTestPlugin(t,
		"id: t.aesivok\nname: T\ndirect_egress: true\npool_size: 1\nentrypoints:\n  probe: probe\n",
		aesIVProbeLua)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	raw, err := m.CallEntrypointJSON("t.aesivok", "probe", map[string]any{
		"ct":  ct,
		"key": keyHex,
		"iv":  ivHex,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Got *string `json:"got"`
		Err string  `json:"err"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	if out.Err != "" || out.Got == nil || *out.Got != "hello mycelium!!!" {
		t.Fatalf("got %s", raw)
	}
}
