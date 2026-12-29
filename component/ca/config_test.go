package ca

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"runtime"
	"sync"
	"testing"
	"time"
)

func generateTestCertificate(t *testing.T, commonName string) (string, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), cert
}

func poolContainsSubject(pool *x509.CertPool, cert *x509.Certificate) bool {
	for _, subject := range pool.Subjects() {
		if bytes.Equal(subject, cert.RawSubject) {
			return true
		}
	}
	return false
}

func saveCertPoolState(t *testing.T) {
	t.Helper()
	mutex.Lock()
	oldPool := globalCertPool.Load()
	oldExtra := append([]string(nil), extraCertPool...)
	oldLastCertificates := append([]string(nil), lastCertificates...)
	oldLastPool := lastCertPool
	mutex.Unlock()
	t.Cleanup(func() {
		mutex.Lock()
		extraCertPool = oldExtra
		globalCertPool.Store(oldPool)
		lastCertificates = oldLastCertificates
		lastCertPool = oldLastPool
		mutex.Unlock()
	})
}

// TestCertificatePoolReloadIsSafeForConcurrentReaders covers the race between
// config reload (ResetCertificate/AddCertificate) and TLS handshakes verifying
// against a pool returned by GetCertPool. Published pools are immutable, so a
// concurrent Subjects call must not observe a pool being populated.
func TestCertificatePoolReloadIsSafeForConcurrentReaders(t *testing.T) {
	saveCertPoolState(t)
	certAPEM, certA := generateTestCertificate(t, "aster-ca-reload-concurrency-a")
	certBPEM, certB := generateTestCertificate(t, "aster-ca-reload-concurrency-b")
	certCPEM, certC := generateTestCertificate(t, "aster-ca-reload-concurrency-c")
	certPEMs := []string{certAPEM, certBPEM, certCPEM}
	for _, certPEM := range certPEMs {
		if !appendCertificate(x509.NewCertPool(), certPEM) {
			t.Fatal("test certificate was not recognized by appendCertificate")
		}
	}

	stop := make(chan struct{})
	ready := make(chan struct{}, 2)
	errCh := make(chan error, 8)
	var readers sync.WaitGroup
	for i := 0; i < 2; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			first := true
			for {
				select {
				case <-stop:
					return
				default:
				}
				pool := GetCertPool()
				if pool == nil {
					select {
					case errCh <- errors.New("GetCertPool returned nil"):
					default:
					}
					return
				}
				_ = pool.Subjects()
				_ = pool.Clone()
				if first {
					first = false
					select {
					case ready <- struct{}{}:
					default:
					}
				}
			}
		}()
	}
	fail := func(format string, args ...any) {
		close(stop)
		readers.Wait()
		t.Fatalf(format, args...)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-ready:
		case err := <-errCh:
			fail("reader failed: %v", err)
		case <-time.After(10 * time.Second):
			fail("reader did not start")
		}
	}

	// Mirror executor.ApplyConfig: reset the pool, then add each custom
	// certificate with a separate call. Yielding between calls lets readers
	// pick up the freshly reset pool while it is still being populated.
	const cycles = 100
	for i := 0; i < cycles; i++ {
		ResetCertificate()
		runtime.Gosched()
		for _, certPEM := range certPEMs {
			if err := AddCertificate(certPEM); err != nil {
				fail("AddCertificate failed on cycle %d: %v", i, err)
			}
			runtime.Gosched()
		}
	}
	ResetCertificate()
	for _, certPEM := range certPEMs {
		if err := AddCertificate(certPEM); err != nil {
			fail("final AddCertificate failed: %v", err)
		}
	}
	close(stop)
	readers.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("reader failed: %v", err)
	default:
	}

	pool := GetCertPool()
	for _, cert := range []*x509.Certificate{certA, certB, certC} {
		if !poolContainsSubject(pool, cert) {
			t.Fatalf("published pool does not contain certificate %q added by AddCertificate", cert.Subject.CommonName)
		}
	}
}

// TestCertificatePoolCopyOnWrite verifies that AddCertificate, ResetCertificate
// and SetTrustCertificates never mutate a pool that was already handed out.
func TestCertificatePoolCopyOnWrite(t *testing.T) {
	saveCertPoolState(t)
	certAPEM, certA := generateTestCertificate(t, "aster-ca-cow-a")
	certBPEM, certB := generateTestCertificate(t, "aster-ca-cow-b")

	ResetCertificate()
	base := GetCertPool()
	if poolContainsSubject(base, certA) || poolContainsSubject(base, certB) {
		t.Fatal("base pool unexpectedly contains a test certificate")
	}

	if err := AddCertificate(certAPEM); err != nil {
		t.Fatalf("AddCertificate(A) failed: %v", err)
	}
	afterA := GetCertPool()
	if afterA == base {
		t.Fatal("AddCertificate reused the previously published pool")
	}
	if poolContainsSubject(base, certA) {
		t.Fatal("AddCertificate mutated the previously published pool")
	}
	if !poolContainsSubject(afterA, certA) {
		t.Fatal("published pool does not contain certificate A")
	}

	if err := AddCertificate(certBPEM); err != nil {
		t.Fatalf("AddCertificate(B) failed: %v", err)
	}
	afterB := GetCertPool()
	if afterB == afterA {
		t.Fatal("second AddCertificate reused the previously published pool")
	}
	if poolContainsSubject(afterA, certB) || !poolContainsSubject(afterA, certA) {
		t.Fatal("previous pool was mutated by a later AddCertificate")
	}
	if !poolContainsSubject(afterB, certA) || !poolContainsSubject(afterB, certB) {
		t.Fatal("published pool does not contain both certificates A and B")
	}

	if err := SetTrustCertificates([]string{certBPEM}); err != nil {
		t.Fatalf("SetTrustCertificates failed: %v", err)
	}
	replaced := GetCertPool()
	if replaced == afterB {
		t.Fatal("SetTrustCertificates reused the previously published pool")
	}
	if poolContainsSubject(replaced, certA) || !poolContainsSubject(replaced, certB) {
		t.Fatal("SetTrustCertificates did not replace the custom certificates")
	}

	if err := SetTrustCertificates([]string{certAPEM, "not a certificate"}); err == nil {
		t.Fatal("SetTrustCertificates accepted an invalid certificate")
	}
	if pool := GetCertPool(); pool != replaced {
		t.Fatal("failed SetTrustCertificates changed the published pool")
	}
	if pool := GetCertPool(); poolContainsSubject(pool, certA) || !poolContainsSubject(pool, certB) {
		t.Fatal("failed SetTrustCertificates mutated the published pool")
	}

	if err := AddCertificate("not a certificate"); err == nil {
		t.Fatal("AddCertificate accepted an invalid certificate")
	}
	if pool := GetCertPool(); pool != replaced {
		t.Fatal("failed AddCertificate changed the published pool")
	}

	ResetCertificate()
	cleared := GetCertPool()
	if cleared == replaced {
		t.Fatal("ResetCertificate reused the previously published pool")
	}
	if !poolContainsSubject(replaced, certB) {
		t.Fatal("ResetCertificate mutated the previously published pool")
	}
	if poolContainsSubject(cleared, certB) {
		t.Fatal("ResetCertificate kept a custom certificate")
	}
}
