package encryption

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestNewServerErrorsDoNotEchoDecryptionValue(t *testing.T) {
	privateKey, _, _, err := GenX25519("")
	if err != nil {
		t.Fatal(err)
	}
	invalidBase64 := strings.Repeat("!", 32)
	shortKey := base64.RawURLEncoding.EncodeToString([]byte("short-key-bytes"))
	cases := map[string]string{
		"xor mode":   "mlkem768x25519plus.nativ.600s." + privateKey,
		"seconds":    "mlkem768x25519plus.native.abc." + privateKey,
		"base64":     "mlkem768x25519plus.native.600s." + invalidBase64,
		"key length": "mlkem768x25519plus.native.600s." + shortKey,
		"format":     "mlkem768x25519plus.native",
	}
	for name, decryption := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewServer(decryption); err == nil {
				t.Fatal("expected an error for an invalid decryption value")
			} else {
				msg := err.Error()
				if strings.Contains(msg, privateKey) || strings.Contains(msg, decryption) || strings.Contains(msg, invalidBase64) || strings.Contains(msg, shortKey) {
					t.Fatalf("error leaks the decryption value: %v", err)
				}
			}
		})
	}
}

func TestGenKeyErrorsDoNotEchoInput(t *testing.T) {
	short := base64.RawURLEncoding.EncodeToString([]byte("short-secret"))
	if _, _, _, err := GenX25519(short); err == nil {
		t.Fatal("expected an error for a short X25519 private key")
	} else if strings.Contains(err.Error(), short) {
		t.Fatalf("error leaks the X25519 private key: %v", err)
	}
	if _, _, _, err := GenMLKEM768(short); err == nil {
		t.Fatal("expected an error for a short ML-KEM-768 seed")
	} else if strings.Contains(err.Error(), short) {
		t.Fatalf("error leaks the ML-KEM-768 seed: %v", err)
	}
}
