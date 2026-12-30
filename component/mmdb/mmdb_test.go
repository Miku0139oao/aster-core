package mmdb

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/oschwald/maxminddb-golang"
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

// optReplaceTarget describes one kind of database for the tests that have to
// hold for both of them.
type optReplaceTarget struct {
	name      string
	path      func() string
	replace   func(path string, data []byte) error
	lookup    func() string
	oldData   string
	newData   string
	oldResult string
	newResult string
}

func optReplaceTargets() []optReplaceTarget {
	ip := net.ParseIP("1.2.3.4")
	return []optReplaceTarget{
		{
			name:      "ip",
			path:      C.Path.MMDB,
			replace:   ReplaceIP,
			lookup:    func() string { return strings.Join(IPInstance().LookupCode(ip), ",") },
			oldData:   "sing-a",
			newData:   "sing-b",
			oldResult: "aa",
			newResult: "bb",
		},
		{
			name:    "asn",
			path:    C.Path.ASN,
			replace: ReplaceASN,
			lookup: func() string {
				asn, name := ASNInstance().LookupASN(ip)
				return asn + " " + name
			},
			oldData:   "ipinfo-a",
			newData:   "ipinfo-b",
			oldResult: "12345 TestNet",
			newResult: "222 NetB",
		},
	}
}

// setup loads the old database from a new home directory. It returns the path of
// the file and makes the test restore whatever it changes about replacing it.
func (target optReplaceTarget) setup(t *testing.T) string {
	t.Helper()
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)
	path := target.path()
	if err := os.WriteFile(path, optMMDBFixture(t, target.oldData), 0o644); err != nil {
		t.Fatal(err)
	}
	target.assertLookup(t, target.oldResult)

	oldRename, oldOpen, oldDelays := renameDatabase, openDatabaseFile, replaceDelays
	t.Cleanup(func() {
		renameDatabase, openDatabaseFile, replaceDelays = oldRename, oldOpen, oldDelays
	})
	// The simulated failures come on top of real ones, so use the delays of the
	// system that has them.
	replaceDelays = defaultReplaceDelays("windows")
	return path
}

func (target optReplaceTarget) assertLookup(t *testing.T, want string) {
	t.Helper()
	if got := target.lookup(); got != want {
		t.Fatalf("lookup = %q, want %q", got, want)
	}
}

// assertFile checks the content of path and that no staged file is left over.
func (target optReplaceTarget) assertFile(t *testing.T, path, fixture string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, optMMDBFixture(t, fixture)) {
		t.Fatalf("the database file does not hold %s", fixture)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("directory holds %v, want only the database", entries)
	}
}

var errOptFileInUse = errors.New("file is in use")

func TestReplaceRetriesRename(t *testing.T) {
	for _, target := range optReplaceTargets() {
		t.Run(target.name, func(t *testing.T) {
			path := target.setup(t)
			attempts := 0
			renameDatabase = func(from, to string) error {
				attempts++
				if attempts <= 2 {
					return errOptFileInUse
				}
				return os.Rename(from, to)
			}

			if err := target.replace(path, optMMDBFixture(t, target.newData)); err != nil {
				t.Fatalf("replace: %v", err)
			}
			if attempts < 3 {
				t.Fatalf("renamed after %d attempts, want at least 3", attempts)
			}
			target.assertLookup(t, target.newResult)
			target.assertFile(t, path, target.newData)
		})
	}
}

func TestReplaceRetriesOpen(t *testing.T) {
	for _, target := range optReplaceTargets() {
		t.Run(target.name, func(t *testing.T) {
			path := target.setup(t)
			attempts := 0
			openDatabaseFile = func(file string) (*maxminddb.Reader, error) {
				attempts++
				if attempts <= 2 {
					return nil, errOptFileInUse
				}
				return maxminddb.Open(file)
			}

			if err := target.replace(path, optMMDBFixture(t, target.newData)); err != nil {
				t.Fatalf("replace: %v", err)
			}
			if attempts < 3 {
				t.Fatalf("opened after %d attempts, want at least 3", attempts)
			}
			target.assertLookup(t, target.newResult)
			target.assertFile(t, path, target.newData)
		})
	}
}

func TestReplaceFailureServesOldDatabase(t *testing.T) {
	for _, target := range optReplaceTargets() {
		t.Run(target.name, func(t *testing.T) {
			path := target.setup(t)
			replaceDelays.rename = []time.Duration{time.Millisecond, time.Millisecond}
			attempts := 0
			renameDatabase = func(string, string) error {
				attempts++
				return errOptFileInUse
			}

			err := target.replace(path, optMMDBFixture(t, target.newData))
			if !errors.Is(err, errOptFileInUse) {
				t.Fatalf("replace error = %v, want %v", err, errOptFileInUse)
			}
			if attempts != 3 {
				t.Fatalf("renamed %d times, want one attempt and two retries", attempts)
			}
			target.assertLookup(t, target.oldResult)
			target.assertFile(t, path, target.oldData)

			// The next update works again.
			renameDatabase = os.Rename
			replaceDelays = defaultReplaceDelays("windows")
			if err := target.replace(path, optMMDBFixture(t, target.newData)); err != nil {
				t.Fatalf("replace after a failure: %v", err)
			}
			target.assertLookup(t, target.newResult)
		})
	}
}

// Lookups must not end up without a database, whatever happens to the file.
func TestReplaceServesNewDatabaseWhenFileCannotBeOpened(t *testing.T) {
	for _, target := range optReplaceTargets() {
		t.Run(target.name, func(t *testing.T) {
			path := target.setup(t)
			replaceDelays.open = []time.Duration{time.Millisecond, time.Millisecond}
			attempts := 0
			openDatabaseFile = func(string) (*maxminddb.Reader, error) {
				attempts++
				return nil, errOptFileInUse
			}

			err := target.replace(path, optMMDBFixture(t, target.newData))
			if !errors.Is(err, errOptFileInUse) {
				t.Fatalf("replace error = %v, want %v", err, errOptFileInUse)
			}
			if attempts != 3 {
				t.Fatalf("opened %d times, want one attempt and two retries", attempts)
			}
			target.assertLookup(t, target.newResult)
			target.assertFile(t, path, target.newData)
		})
	}
}

func TestReplaceDelaysAreBounded(t *testing.T) {
	delays := defaultReplaceDelays("windows")
	if len(delays.rename) == 0 || len(delays.open) == 0 {
		t.Fatalf("Windows delays = %+v, want retries for both steps", delays)
	}
	var total time.Duration
	for _, delay := range append(slices.Clone(delays.rename), delays.open...) {
		total += delay
	}
	if total > time.Second {
		t.Fatalf("lookups can be held up for %s, want at most one second", total)
	}
	if delays := defaultReplaceDelays("linux"); len(delays.rename) != 0 || len(delays.open) != 0 {
		t.Fatalf("Linux delays = %+v, want none", delays)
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
