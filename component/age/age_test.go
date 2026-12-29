package age_test

import (
	"testing"

	"github.com/Miku0139oao/aster-core/component/age"
)

func TestMainRejectsMissingArgumentsWithUsage(t *testing.T) {
	testCases := []struct {
		name string
		args []string
		want string
	}{
		{"convert", []string{"convert"}, "Using: age convert <secret_key>"},
		{"decrypt", []string{"decrypt", "secret", "source"}, "Using: age decrypt <secret_key> <source_file> <target_file>"},
		{"encrypt", []string{"encrypt", "public", "source"}, "Using: age encrypt <public_key> <source_file> <target_file>"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("Main(%q) did not panic", tc.args)
				}
				if msg, ok := r.(string); !ok || msg != tc.want {
					t.Fatalf("Main(%q) panic = %v, want usage %q", tc.args, r, tc.want)
				}
			}()
			age.Main(tc.args)
		})
	}
}

func TestAge(t *testing.T) {
	testCases := []struct {
		name string
		gen  func() (string, string, error)
	}{
		{"X25519", age.GenX25519KeyPair},
		{"MLKEM768X25519", age.GenHybridKeyPair},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			secretKey, publicKey, err := tc.gen()
			if err != nil {
				t.Fatal(err)
			}
			t.Log(secretKey, publicKey)
			publicKeys, err := age.ToPublicKeys(secretKey)
			if err != nil {
				t.Fatal(err)
			}
			if len(publicKeys) != 1 {
				t.Fatal("public keys length is not equal to 1")
			}
			if publicKeys[0] != publicKey {
				t.Fatal("public key is not equal")
			}
			rawData := []byte("hello world")
			encryptData, err := age.EncryptBytes(rawData, publicKey)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(string(encryptData))
			decryptData, err := age.DecryptBytes(encryptData, secretKey)
			if err != nil {
				t.Fatal(err)
			}
			if string(decryptData) != string(rawData) {
				t.Fatal("decrypt data is not equal to raw data")
			}
		})
	}
}
