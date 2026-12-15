package mmdb

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
)

// TestReplaceIPConcurrentLookups exercises the reader swap under the race
// detector. Every lookup must observe a complete, live database: a lookup that
// raced with Close would return an error and therefore no country code.
func TestReplaceIPConcurrentLookups(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)
	path := C.Path.MMDB()
	if path == "" {
		t.Fatal("empty MMDB path")
	}
	dataA := optMMDBFixture(t, "sing-a")
	dataB := optMMDBFixture(t, "sing-b")
	if err := os.WriteFile(path, dataA, 0o644); err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP("1.2.3.4")
	ip2 := net.ParseIP("1.2.3.5")
	allowed := map[string]map[string]bool{
		"1.2.3.4": {"aa": true, "bb": true},
		"1.2.3.5": {"zz": true, "yy": true},
	}

	if got := IPInstance().LookupCode(ip); len(got) != 1 || got[0] != "aa" {
		t.Fatalf("initial LookupCode = %#v, want [aa]", got)
	}

	const readers = 6
	stop := make(chan struct{})
	errCh := make(chan error, readers)
	var ready sync.WaitGroup
	ready.Add(readers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, target := range []net.IP{ip, ip2} {
					codes := IPInstance().LookupCode(target)
					if len(codes) != 1 || !allowed[target.String()][codes[0]] {
						select {
						case errCh <- fmt.Errorf("LookupCode(%s) = %#v during swap", target, codes):
						default:
						}
						return
					}
				}
				runtime.Gosched()
			}
		}()
	}
	ready.Wait()
	close(start)

	for i := 0; i < 40; i++ {
		data := dataA
		if i%2 == 1 {
			data = dataB
		}
		if err := ReplaceIP(path, data); err != nil {
			t.Fatalf("ReplaceIP iteration %d: %v", i, err)
		}
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
	if got := IPInstance().LookupCode(ip); len(got) != 1 || !allowed[ip.String()][got[0]] {
		t.Fatalf("final LookupCode = %#v", got)
	}
}

func TestReplaceASNConcurrentLookups(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)
	path := C.Path.ASN()
	if path == "" {
		t.Fatal("empty ASN path")
	}
	dataA := optMMDBFixture(t, "ipinfo-a")
	dataB := optMMDBFixture(t, "ipinfo-b")
	if err := os.WriteFile(path, dataA, 0o644); err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP("1.2.3.4")

	if asn, name := ASNInstance().LookupASN(ip); asn != "12345" || name != "TestNet" {
		t.Fatalf("initial LookupASN = (%q, %q), want (12345, TestNet)", asn, name)
	}

	const readers = 6
	stop := make(chan struct{})
	errCh := make(chan error, readers)
	var ready sync.WaitGroup
	ready.Add(readers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				asn, name := ASNInstance().LookupASN(ip)
				if !(asn == "12345" && name == "TestNet") && !(asn == "222" && name == "NetB") {
					select {
					case errCh <- fmt.Errorf("LookupASN(%s) = (%q, %q) during swap", ip, asn, name):
					default:
					}
					return
				}
				runtime.Gosched()
			}
		}()
	}
	ready.Wait()
	close(start)

	for i := 0; i < 40; i++ {
		data := dataA
		if i%2 == 1 {
			data = dataB
		}
		if err := ReplaceASN(path, data); err != nil {
			t.Fatalf("ReplaceASN iteration %d: %v", i, err)
		}
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

// TestReplaceIPLeavesOldFileOnFailedStaging checks that a failed temp write
// keeps the database file on disk serialized as before.
func TestReplaceIPLeavesOldFileOnFailedStaging(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)
	path := filepath.Join(dir, "geoip.metadb")
	dataA := optMMDBFixture(t, "sing-a")
	if err := os.WriteFile(path, dataA, 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "no-such-dir", "geoip.metadb")
	if err := ReplaceIP(missing, optMMDBFixture(t, "sing-b")); err == nil {
		t.Fatal("expected staging failure")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(dataA) {
		t.Fatal("existing database file changed after failed replace")
	}
}
