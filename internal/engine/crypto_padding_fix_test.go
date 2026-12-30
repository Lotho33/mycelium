package engine

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// aesRawCBCEncrypt encrypts arbitrary (unpadded) bytes with AES-CBC, so a probe
// can pin exactly which bytes mycelium.crypto.aes_decrypt will decrypt to.
func aesRawCBCEncrypt(t *testing.T, key, iv, plaintext []byte) string {
	t.Helper()
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(plaintext)%aes.BlockSize != 0 {
		t.Fatalf("probe plaintext %d bytes is not a block-size multiple", len(plaintext))
	}
	ct := make([]byte, len(plaintext))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, plaintext)
	return base64.StdEncoding.EncodeToString(ct)
}

// aesRawCBCDecrypt returns the raw CBC decryption of ctB64 under key/iv.
func aesRawCBCDecrypt(t *testing.T, key, iv []byte, ctB64 string) []byte {
	t.Helper()
	ct, err := base64.StdEncoding.DecodeString(ctB64)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out, ct)
	return out
}

// wellFormedPKCS7 reports whether out ends with a well-formed PKCS#7 block,
// using the rule aes_decrypt must enforce.
func wellFormedPKCS7(out []byte) bool {
	if len(out) == 0 {
		return false
	}
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(out) {
		return false
	}
	for _, b := range out[len(out)-pad:] {
		if int(b) != pad {
			return false
		}
	}
	return true
}

// callAesDecrypt drives mycelium.crypto.aes_decrypt directly and reports
// whether the plaintext was pushed (true) or nil (false), plus the err string.
func callAesDecrypt(t *testing.T, ctB64, keyHex, ivHex string) (plain string, pushed bool, errMsg string) {
	t.Helper()
	L := lua.NewState()
	t.Cleanup(L.Close)
	m := L.NewTable()
	m.RawSetString("crypto", buildCryptoModule(L))
	L.SetGlobal("mycelium", m)

	crypto := m.RawGetString("crypto").(*lua.LTable)
	err := L.CallByParam(lua.P{Fn: crypto.RawGetString("aes_decrypt"), NRet: 2, Protect: true},
		lua.LString(ctB64), lua.LString(keyHex), lua.LString(ivHex))
	if err != nil {
		t.Fatalf("aes_decrypt raised a Lua error instead of returning (nil, err): %v", err)
	}
	plainV, pushed := L.Get(-2).(lua.LString)
	errV, _ := L.Get(-1).(lua.LString)
	return string(plainV), pushed, string(errV)
}

// A ciphertext whose last plaintext byte cannot be a pad count (0, > 16) or is
// not repeated by its neighbours must fail: without the check the SDK returns
// garbage bytes with err == nil, so a plugin reads corruption as a good token.
func TestSDKCryptoAESDecryptRejectsMalformedPKCS7Padding(t *testing.T) {
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	iv := make([]byte, aes.BlockSize)
	for i := range iv {
		iv[i] = byte(i + 17)
	}

	body := bytes.Repeat([]byte{0x41}, aes.BlockSize)
	cases := []struct {
		name      string
		plaintext []byte
	}{
		{"pad byte zero", append(append([]byte{}, body[:aes.BlockSize-1]...), 0x00)},
		{"pad byte above block size", append(append([]byte{}, body[:aes.BlockSize-1]...), 0x20)},
		{"pad count not repeated", append(append([]byte{}, body[:aes.BlockSize-1]...), 0x04)},
		{"empty ciphertext", []byte{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctB64 := aesRawCBCEncrypt(t, key, iv, tc.plaintext)
			decrypted := aesRawCBCDecrypt(t, key, iv, ctB64)
			if !bytes.Equal(decrypted, tc.plaintext) {
				t.Fatalf("probe is broken: ciphertext decrypts to %x, want %x", decrypted, tc.plaintext)
			}
			if wellFormedPKCS7(decrypted) {
				t.Fatalf("probe is broken: %x is well-formed padding, so it cannot test rejection", decrypted)
			}
			plain, pushed, errMsg := callAesDecrypt(t, ctB64, hex.EncodeToString(key), hex.EncodeToString(iv))
			if pushed {
				t.Fatalf("malformed padding returned a plaintext (%d bytes, %x) with no error", len(plain), plain)
			}
			if !strings.Contains(errMsg, "padding") {
				t.Fatalf("err = %q, want a padding error", errMsg)
			}
		})
	}
}

// CBC has no MAC: a ciphertext made with another key decrypts to unrelated
// bytes. It must not be reported as a successful decryption.
func TestSDKCryptoAESDecryptWrongKeyFails(t *testing.T) {
	keyA := make([]byte, 16)
	for i := range keyA {
		keyA[i] = byte(i + 1)
	}
	iv := make([]byte, aes.BlockSize)
	for i := range iv {
		iv[i] = byte(i + 17)
	}
	token := "tok-1234567890abcdef"
	pad := aes.BlockSize - len(token)%aes.BlockSize
	padded := append([]byte(token), bytes.Repeat([]byte{byte(pad)}, pad)...)
	ctB64 := aesRawCBCEncrypt(t, keyA, iv, padded)

	var wrongKey []byte
	for i := 0; i < 64 && wrongKey == nil; i++ {
		cand := make([]byte, 16)
		for j := range cand {
			cand[j] = byte(0x80 + i + j)
		}
		if !wellFormedPKCS7(aesRawCBCDecrypt(t, cand, iv, ctB64)) {
			wrongKey = cand
		}
	}
	if wrongKey == nil {
		t.Fatal("no candidate key produced malformed padding: probe is broken")
	}

	plain, pushed, errMsg := callAesDecrypt(t, ctB64, hex.EncodeToString(wrongKey), hex.EncodeToString(iv))
	if pushed {
		t.Fatalf("wrong key returned %d bytes of garbage (%q) with no error", len(plain), plain)
	}
	if !strings.Contains(errMsg, "padding") {
		t.Fatalf("err = %q, want a padding error", errMsg)
	}
}

// Control arm: well-formed padding (both a partial and a full block) still
// decrypts to the exact plaintext with no error.
func TestSDKCryptoAESDecryptValidPaddingControl(t *testing.T) {
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	iv := make([]byte, aes.BlockSize)
	for i := range iv {
		iv[i] = byte(i + 17)
	}
	for _, plaintext := range []string{"tok-1234567890abcdef", "0123456789abcdef"} {
		pad := aes.BlockSize - len(plaintext)%aes.BlockSize
		padded := append([]byte(plaintext), bytes.Repeat([]byte{byte(pad)}, pad)...)
		plain, pushed, errMsg := callAesDecrypt(t,
			aesRawCBCEncrypt(t, key, iv, padded), hex.EncodeToString(key), hex.EncodeToString(iv))
		if !pushed || plain != plaintext || errMsg != "" {
			t.Fatalf("plaintext %q: got %q (pushed=%v, err=%q)", plaintext, plain, pushed, errMsg)
		}
	}
}
