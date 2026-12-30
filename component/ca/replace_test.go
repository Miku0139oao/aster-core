package ca

import (
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func currentCertificates() []string {
	mutex.Lock()
	defer mutex.Unlock()
	return slices.Clone(extraCertPool)
}

func replaceCertificates(t *testing.T, certs ...string) (rollback func()) {
	t.Helper()
	errs, rollback := ReplaceCertificates(certs)
	if len(errs) != 0 {
		t.Fatalf("ReplaceCertificates reported valid certificates: %v", errs)
	}
	if rollback == nil {
		t.Fatal("ReplaceCertificates returned a nil rollback")
	}
	return rollback
}

func TestReplaceCertificates(t *testing.T) {
	certAPEM, certA := generateTestCertificate(t, "aster-ca-replace-a")
	certBPEM, certB := generateTestCertificate(t, "aster-ca-replace-b")
	certCPEM, certC := generateTestCertificate(t, "aster-ca-replace-c")

	t.Run("invalid certificates are skipped", func(t *testing.T) {
		saveCertPoolState(t)
		ResetCertificate()

		const invalid = "definitely-not-a-certificate"
		errs, rollback := ReplaceCertificates([]string{certAPEM, invalid, "", string(certB.Raw)})
		if rollback == nil {
			t.Fatal("ReplaceCertificates returned a nil rollback")
		}
		if len(errs) != 2 {
			t.Fatalf("expected 2 errors, got %v", errs)
		}
		for i, position := range []string{"#2", "#3"} {
			if !strings.Contains(errs[i].Error(), position) {
				t.Fatalf("error %q does not name certificate %s", errs[i], position)
			}
			if strings.Contains(errs[i].Error(), invalid) {
				t.Fatalf("error %q contains the certificate", errs[i])
			}
		}
		pool := GetCertPool()
		if !poolContainsSubject(pool, certA) || !poolContainsSubject(pool, certB) {
			t.Fatal("a valid certificate was dropped together with the invalid ones")
		}
		if got := currentCertificates(); !slices.Equal(got, []string{certAPEM, string(certB.Raw)}) {
			t.Fatalf("expected only the valid certificates in the list, got %d entries", len(got))
		}
	})

	t.Run("unchanged list keeps the pool", func(t *testing.T) {
		saveCertPoolState(t)
		if err := SetTrustCertificates([]string{certAPEM, certBPEM}); err != nil {
			t.Fatalf("SetTrustCertificates failed: %v", err)
		}
		published := GetCertPool()

		rollback := replaceCertificates(t, certAPEM, certBPEM)
		if GetCertPool() != published {
			t.Fatal("an unchanged list was rebuilt")
		}
		rollback()
		if GetCertPool() != published {
			t.Fatal("rolling back an unchanged list changed the pool")
		}

		// Skipped entries are not part of the list that is compared.
		errs, _ := ReplaceCertificates([]string{certAPEM, "", certBPEM})
		if len(errs) != 1 {
			t.Fatalf("expected 1 error, got %v", errs)
		}
		if GetCertPool() != published {
			t.Fatal("an empty entry caused the pool to be rebuilt")
		}

		replaceCertificates(t, certBPEM, certAPEM)
		if GetCertPool() == published {
			t.Fatal("a different list kept the old pool")
		}
	})

	t.Run("applying a parsed list publishes the same pool", func(t *testing.T) {
		saveCertPoolState(t)
		ResetCertificate()
		before := GetCertPool()

		rollback := replaceCertificates(t, certAPEM)
		parsed := GetCertPool()
		if parsed == before {
			t.Fatal("a new list did not publish a new pool")
		}
		rollback()
		if GetCertPool() != before {
			t.Fatal("rollback did not restore the previous pool")
		}

		replaceCertificates(t, certAPEM)
		if GetCertPool() != parsed {
			t.Fatal("applying the parsed list built another pool")
		}
	})

	t.Run("failed parse leaves the applied list alone", func(t *testing.T) {
		saveCertPoolState(t)
		ResetCertificate()
		replaceCertificates(t, certAPEM)
		applied := GetCertPool()

		replaceCertificates(t, certBPEM)()
		if GetCertPool() != applied {
			t.Fatal("rollback did not restore the applied pool")
		}
		replaceCertificates(t, certAPEM)
		if GetCertPool() != applied {
			t.Fatal("the applied list was rebuilt after another list was rolled back")
		}
	})

	t.Run("removing every certificate", func(t *testing.T) {
		saveCertPoolState(t)
		ResetCertificate()
		replaceCertificates(t, certAPEM)
		withA := GetCertPool()

		replaceCertificates(t)
		if poolContainsSubject(GetCertPool(), certA) {
			t.Fatal("a removed certificate is still trusted")
		}
		if !poolContainsSubject(withA, certA) {
			t.Fatal("a pool that was already handed out was modified")
		}
	})

	t.Run("rollback runs once", func(t *testing.T) {
		saveCertPoolState(t)
		ResetCertificate()
		before := GetCertPool()

		rollback := replaceCertificates(t, certAPEM)
		rollback()
		if GetCertPool() != before {
			t.Fatal("rollback did not restore the previous pool")
		}
		if got := currentCertificates(); len(got) != 0 {
			t.Fatalf("rollback left %d certificates in the list", len(got))
		}

		replaceCertificates(t, certBPEM)
		withB := GetCertPool()
		rollback()
		if GetCertPool() != withB {
			t.Fatal("a second rollback changed the published pool")
		}
		if got := currentCertificates(); !slices.Equal(got, []string{certBPEM}) {
			t.Fatal("a second rollback changed the certificate list")
		}
	})

	t.Run("rollback list is independent of later additions", func(t *testing.T) {
		saveCertPoolState(t)
		ResetCertificate()
		// The skipped entry leaves spare capacity behind the kept one.
		if errs, _ := ReplaceCertificates([]string{certAPEM, ""}); len(errs) != 1 {
			t.Fatalf("expected 1 error, got %v", errs)
		}
		if err := AddCertificate(certBPEM); err != nil {
			t.Fatalf("AddCertificate failed: %v", err)
		}
		rollback := replaceCertificates(t, certAPEM)
		if err := AddCertificate(certCPEM); err != nil {
			t.Fatalf("AddCertificate failed: %v", err)
		}
		rollback()
		if got := currentCertificates(); !slices.Equal(got, []string{certAPEM, certBPEM}) {
			t.Fatal("rollback did not restore the previous certificate list")
		}
		pool := GetCertPool()
		if !poolContainsSubject(pool, certB) || poolContainsSubject(pool, certC) {
			t.Fatal("rollback did not restore the previous pool")
		}
	})

	t.Run("nothing published yet", func(t *testing.T) {
		saveCertPoolState(t)
		mutex.Lock()
		extraCertPool = nil
		globalCertPool.Store(nil)
		mutex.Unlock()

		rollback := replaceCertificates(t, certAPEM)
		if !poolContainsSubject(GetCertPool(), certA) {
			t.Fatal("the certificate was not published")
		}
		rollback()
		restored := globalCertPool.Load()
		if restored == nil {
			t.Fatal("rollback removed the published pool")
		}
		if poolContainsSubject(restored, certA) {
			t.Fatal("rollback kept the certificate")
		}
	})
}

// TestReplaceCertificatesIsAtomicForReaders replaces lists that share one
// certificate while readers keep loading the pool: none of them may ever see a
// pool without the shared certificate.
func TestReplaceCertificatesIsAtomicForReaders(t *testing.T) {
	saveCertPoolState(t)
	keptPEM, kept := generateTestCertificate(t, "aster-ca-replace-kept")
	firstPEM, _ := generateTestCertificate(t, "aster-ca-replace-first")
	secondPEM, _ := generateTestCertificate(t, "aster-ca-replace-second")
	others := []string{firstPEM, secondPEM}

	ResetCertificate()
	replaceCertificates(t, keptPEM)

	const readerCount = 2
	stop := make(chan struct{})
	ready := make(chan struct{}, readerCount)
	var missing atomic.Bool
	var readers sync.WaitGroup
	for i := 0; i < readerCount; i++ {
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
				if !poolContainsSubject(GetCertPool(), kept) {
					missing.Store(true)
				}
				if first {
					first = false
					ready <- struct{}{}
				}
			}
		}()
	}
	for i := 0; i < readerCount; i++ {
		<-ready
	}

	const cycles = 100
	for i := 0; i < cycles; i++ {
		errs, rollback := ReplaceCertificates([]string{keptPEM, others[i%len(others)]})
		if len(errs) != 0 {
			t.Errorf("ReplaceCertificates failed on cycle %d: %v", i, errs)
			break
		}
		runtime.Gosched()
		if i%3 == 0 {
			rollback()
		}
	}
	close(stop)
	readers.Wait()

	if missing.Load() {
		t.Fatal("a reader saw a pool without the certificate that is in every list")
	}
}
