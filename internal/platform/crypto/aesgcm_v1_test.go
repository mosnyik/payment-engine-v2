package crypto

import (
	"encoding/hex"
	"testing"
)

// Produced by v1's encryptAES256 (Node crypto, aes-256-gcm) — a value in
// v1's HD_SEED_PHRASE_ENCRYPTED format must decrypt unchanged.
const (
	v1KeyHex    = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	v1Encrypted = "wmnO99+fr2VN515p:ksyXu03QmfMlU/qGtEK60w==:MNLSLWlpPe8u9Ov+UFh4aMBoqdwXaY5mJk0vwM9jyGO0eAuwxz/0a0URuwOs2kY0guoHZE1IbsvG0yNE2PKMv0IYiHFxmj2lAPKUc+4dGJuCuiuU9mbPhK5EF55S"
	v1Plaintext = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
)

func TestDecryptV1_ReadsV1Values(t *testing.T) {
	key, _ := hex.DecodeString(v1KeyHex)
	a, err := NewAESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.DecryptV1(v1Encrypted)
	if err != nil {
		t.Fatalf("decrypt v1 value: %v", err)
	}
	if got != v1Plaintext {
		t.Fatalf("got %q", got)
	}
}

func TestEncryptV1_RoundTripAndTamper(t *testing.T) {
	key, _ := hex.DecodeString(v1KeyHex)
	a, _ := NewAESGCM(key)
	enc, err := a.EncryptV1("secret words")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.DecryptV1(enc); err != nil || got != "secret words" {
		t.Fatalf("round trip: %q %v", got, err)
	}
	other, _ := NewAESGCM(make([]byte, 32))
	if _, err := other.DecryptV1(enc); err == nil {
		t.Fatalf("expected a wrong key to fail")
	}
	for _, bad := range []string{"", "a:b", "!!:!!:!!", v1Encrypted[:len(v1Encrypted)-4] + "AAAA"} {
		if _, err := a.DecryptV1(bad); err == nil {
			t.Fatalf("expected %q to fail", bad)
		}
	}
}
