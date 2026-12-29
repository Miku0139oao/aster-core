//go:build !windows

package age_test

import (
	"os"
	"path/filepath"
	"testing"
)

func filePermissions(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestDecryptCreatesPrivateFile(t *testing.T) {
	secretKey, publicKey := newKeyPair(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "config.age")
	writeFile(t, source, encryptConfig(t, publicKey))

	created := filepath.Join(dir, "created.yaml")
	if _, err := runAge("", "decrypt", secretKey, source, created); err != nil {
		t.Fatal(err)
	}
	if mode := filePermissions(t, created); mode != 0o600 {
		t.Fatalf("new file has permissions %o, want 600", mode)
	}

	existing := filepath.Join(dir, "existing.yaml")
	writeFile(t, existing, "existing")
	if err := os.Chmod(existing, 0o644); err != nil { // independent of the umask
		t.Fatal(err)
	}
	if _, err := runAge("", "decrypt", secretKey, source, existing); err != nil {
		t.Fatal(err)
	}
	if mode := filePermissions(t, existing); mode != 0o644 {
		t.Fatalf("existing file has permissions %o, want 644", mode)
	}
	if content := readFile(t, existing); content != plainConfig {
		t.Fatalf("existing file contains %q, want %q", content, plainConfig)
	}
}

func TestEncryptKeepsDefaultPermissions(t *testing.T) {
	_, publicKey := newKeyPair(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "config.yaml")
	writeFile(t, source, plainConfig) // created with 0644 under the same umask

	target := filepath.Join(dir, "config.age")
	if _, err := runAge("", "encrypt", publicKey, source, target); err != nil {
		t.Fatal(err)
	}
	if got, want := filePermissions(t, target), filePermissions(t, source); got != want {
		t.Fatalf("encrypted file has permissions %o, want %o", got, want)
	}
}
