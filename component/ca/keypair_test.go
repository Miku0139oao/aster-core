package ca

import (
	"bytes"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/tls"
)

type testKeyPair struct {
	certificate string
	privateKey  string
	fingerprint string
}

type keyPairObservation struct {
	phase int32
	id    int32
}

func newTestKeyPair(t *testing.T) testKeyPair {
	t.Helper()
	certificate, privateKey, fingerprint, err := NewRandomTLSKeyPair(KeyPairTypeP256)
	if err != nil {
		t.Fatalf("NewRandomTLSKeyPair: %v", err)
	}
	return testKeyPair{certificate: certificate, privateKey: privateKey, fingerprint: fingerprint}
}

func verifyTestKeyPair(cert *tls.Certificate, known map[string]bool) (string, error) {
	if cert == nil || len(cert.Certificate) == 0 {
		return "", errors.New("loaded certificate is empty")
	}
	fingerprint := CalculateFingerprint(cert.Certificate[0])
	if !known[fingerprint] {
		return "", fmt.Errorf("unexpected certificate fingerprint %s", fingerprint)
	}
	signer, ok := cert.PrivateKey.(crypto.Signer)
	if !ok {
		return "", fmt.Errorf("private key type %T is not a crypto.Signer", cert.PrivateKey)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return "", fmt.Errorf("parse certificate: %w", err)
	}
	leafPublic, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil {
		return "", fmt.Errorf("marshal certificate public key: %w", err)
	}
	keyPublic, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return "", fmt.Errorf("marshal private key public part: %w", err)
	}
	if !bytes.Equal(leafPublic, keyPublic) {
		return "", errors.New("certificate and private key do not match")
	}
	return fingerprint, nil
}

func TestLoadCertificatesInvalidFile(t *testing.T) {
	dir := t.TempDir()
	oldHome := C.Path.HomeDir()
	C.SetHomeDir(dir)
	defer C.SetHomeDir(oldHome)

	valid := newTestKeyPair(t)

	certPath := filepath.Join(dir, "client-ca.pem")
	if err := os.WriteFile(certPath, []byte(valid.certificate), 0o600); err != nil {
		t.Fatal(err)
	}
	if pool, err := LoadCertificates(certPath); err != nil || pool == nil {
		t.Fatalf("LoadCertificates(valid file) = %v, %v; want pool", pool, err)
	}
	if pool, err := LoadCertificates(valid.certificate); err != nil || pool == nil {
		t.Fatalf("LoadCertificates(valid inline) = %v, %v; want pool", pool, err)
	}

	if err := os.WriteFile(certPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pool, err := LoadCertificates(certPath); err == nil || pool != nil {
		t.Fatalf("LoadCertificates(garbage file) = %v, %v; want error", pool, err)
	}
	if err := os.WriteFile(certPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if pool, err := LoadCertificates(certPath); err == nil || pool != nil {
		t.Fatalf("LoadCertificates(empty file) = %v, %v; want error", pool, err)
	}
	if pool, err := LoadCertificates(filepath.Join(dir, "missing.pem")); err == nil || pool != nil {
		t.Fatalf("LoadCertificates(missing file) = %v, %v; want error", pool, err)
	}
}

// TestTLSKeyPairLoaderHotReloadConcurrentReads covers the pointer race where
// the file watcher replaced the captured tls.Certificate while callers read
// the certificate returned by the loader. Readers keep loading the key pair
// while the test rewrites both files and waits for each reload to be observed.
func TestTLSKeyPairLoaderHotReloadConcurrentReads(t *testing.T) {
	dir := t.TempDir()
	oldHome := C.Path.HomeDir()
	C.SetHomeDir(dir)
	defer C.SetHomeDir(oldHome)

	first := newTestKeyPair(t)
	second := newTestKeyPair(t)
	if first.fingerprint == second.fingerprint {
		t.Fatal("generated key pairs share a fingerprint")
	}
	known := map[string]bool{first.fingerprint: true, second.fingerprint: true}

	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	writeKeyPair := func(kp testKeyPair) error {
		if err := os.WriteFile(certPath, []byte(kp.certificate), 0o600); err != nil {
			return err
		}
		return os.WriteFile(keyPath, []byte(kp.privateKey), 0o600)
	}
	if err := writeKeyPair(first); err != nil {
		t.Fatalf("write initial key pair: %v", err)
	}

	loader, err := NewTLSKeyPairLoader(certPath, keyPath)
	if err != nil {
		t.Fatalf("NewTLSKeyPairLoader: %v", err)
	}
	initial, err := loader()
	if err != nil {
		t.Fatalf("initial load failed: %v", err)
	}
	fingerprint, err := verifyTestKeyPair(initial, known)
	if err != nil {
		t.Fatalf("initial certificate invalid: %v", err)
	}
	if fingerprint != first.fingerprint {
		t.Fatalf("initial fingerprint = %s, want %s", fingerprint, first.fingerprint)
	}

	var (
		phase    atomic.Int32
		stop     = make(chan struct{})
		errCh    = make(chan error, 8)
		observed = make(chan keyPairObservation, 64)
		readers  sync.WaitGroup
	)
	phase.Store(1)
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			var last keyPairObservation
			for {
				select {
				case <-stop:
					return
				default:
				}
				currentPhase := phase.Load()
				cert, err := loader()
				if err != nil {
					select {
					case errCh <- fmt.Errorf("loader failed: %w", err):
					default:
					}
					return
				}
				fingerprint, err := verifyTestKeyPair(cert, known)
				if err != nil {
					select {
					case errCh <- fmt.Errorf("loader returned invalid key pair: %w", err):
					default:
					}
					return
				}
				var id int32
				switch fingerprint {
				case first.fingerprint:
					id = 1
				case second.fingerprint:
					id = 2
				}
				obs := keyPairObservation{phase: currentPhase, id: id}
				if obs != last {
					last = obs
					select {
					case observed <- obs:
					case <-stop:
						return
					}
				}
			}
		}()
	}

	waitForObservation := func(wantPhase, wantID int32, wantName string) {
		t.Helper()
		deadline := time.NewTimer(10 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case obs := <-observed:
				if obs.phase == wantPhase && obs.id == wantID {
					return
				}
			case err := <-errCh:
				close(stop)
				readers.Wait()
				t.Fatalf("reader failed: %v", err)
			case <-deadline.C:
				close(stop)
				readers.Wait()
				t.Fatalf("timed out waiting for the %s key pair to be observed (phase %d)", wantName, wantPhase)
			}
		}
	}
	reload := func(kp testKeyPair, id int32, name string) {
		t.Helper()
		nextPhase := phase.Add(1)
		if err := writeKeyPair(kp); err != nil {
			close(stop)
			readers.Wait()
			t.Fatalf("write %s key pair: %v", name, err)
		}
		waitForObservation(nextPhase, id, name)
	}

	waitForObservation(1, 1, "first")
	reload(second, 2, "second")
	reload(first, 1, "first")
	reload(second, 2, "second")

	close(stop)
	readers.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("reader failed: %v", err)
	default:
	}
}
