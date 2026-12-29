package mmdb

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/oschwald/maxminddb-golang"
)

// optResetMMDBState restores the package-level readers to their unloaded state so
// tests do not leak state into each other.
func optResetMMDBState(t *testing.T) {
	t.Helper()
	reset := func() {
		ipMu.Lock()
		if ipReader != nil {
			_ = ipReader.Close()
		}
		ipReader, ipType, ipLoaded = nil, typeMaxmind, false
		ipMu.Unlock()

		asnMu.Lock()
		if asnReader != nil {
			_ = asnReader.Close()
		}
		asnReader, asnLoaded = nil, false
		asnMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

func optSetTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	old := C.Path.HomeDir()
	C.SetHomeDir(dir)
	t.Cleanup(func() { C.SetHomeDir(old) })
}

func TestLookupWithoutDatabaseReturnsEmpty(t *testing.T) {
	optResetMMDBState(t)
	optSetTestHomeDir(t, t.TempDir())

	if got := IPInstance().LookupCode(net.ParseIP("1.2.3.4")); len(got) != 0 {
		t.Fatalf("LookupCode without MMDB = %#v, want empty", got)
	}
	if asn, name := ASNInstance().LookupASN(net.ParseIP("1.2.3.4")); asn != "" || name != "" {
		t.Fatalf("LookupASN without MMDB = (%q, %q), want empty", asn, name)
	}
}

func TestLookupASNIPInfoHitAndMiss(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)

	asnPath := C.Path.ASN()
	if asnPath == "" {
		t.Fatal("empty ASN path")
	}
	if err := os.WriteFile(asnPath, optMMDBFixture(t, "ipinfo-a"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		ip       string
		wantASN  string
		wantName string
	}{
		{"1.2.3.4", "12345", "TestNet"},
		{"192.168.1.1", "", ""}, // private address absent from the DB
		{"8.8.8.8", "", ""},     // public address absent from the DB
		{"1.2.3.5", "", ""},     // "AS" prefix only
		{"1.2.3.6", "", ""},     // empty asn
		{"1.2.3.7", "", ""},     // missing asn field
	}
	for _, c := range cases {
		asn, name := ASNInstance().LookupASN(net.ParseIP(c.ip))
		if asn != c.wantASN || name != c.wantName {
			t.Errorf("LookupASN(%s) = (%q, %q), want (%q, %q)", c.ip, asn, name, c.wantASN, c.wantName)
		}
	}
}

func TestLookupASNIPInfoDirectAndClosedReader(t *testing.T) {
	reader, err := maxminddb.FromBytes(optMMDBFixture(t, "ipinfo-a"))
	if err != nil {
		t.Fatal(err)
	}
	direct := ASNReader{Reader: reader}
	if asn, name := direct.LookupASN(net.ParseIP("1.2.3.4")); asn != "12345" || name != "TestNet" {
		t.Fatalf("direct LookupASN hit = (%q, %q)", asn, name)
	}
	if asn, name := direct.LookupASN(net.ParseIP("192.168.1.1")); asn != "" || name != "" {
		t.Fatalf("direct LookupASN miss = (%q, %q)", asn, name)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	// A closed reader makes Lookup return an error; it must yield an empty
	// result instead of panicking on result.ASN slicing.
	if asn, name := direct.LookupASN(net.ParseIP("1.2.3.4")); asn != "" || name != "" {
		t.Fatalf("closed LookupASN = (%q, %q), want empty", asn, name)
	}
}

func TestLookupCodeDirectMetaV0Reader(t *testing.T) {
	reader, err := maxminddb.FromBytes(optMMDBFixture(t, "meta-v0"))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ip := IPReader{Reader: reader, databaseType: typeMetaV0}
	if got := ip.LookupCode(net.ParseIP("1.2.3.4")); !reflect.DeepEqual(got, []string{"AA", "BB"}) {
		t.Fatalf("direct LookupCode = %#v", got)
	}
}

func TestLookupCodeMetaV0SkipsNonStringElements(t *testing.T) {
	optResetMMDBState(t)
	LoadFromBytes(optMMDBFixture(t, "meta-v0"))
	if ipType != typeMetaV0 {
		t.Fatalf("database type = %d, want typeMetaV0", ipType)
	}

	cases := []struct {
		ip   string
		want []string
	}{
		{"1.2.3.4", []string{"AA", "BB"}}, // slice with a non-string element
		{"1.2.3.5", []string{"SINGLE"}},
		{"192.168.1.1", []string{}},
	}
	for _, c := range cases {
		got := IPInstance().LookupCode(net.ParseIP(c.ip))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("LookupCode(%s) = %#v, want %#v", c.ip, got, c.want)
		}
	}
}

func TestReplaceIPFailureKeepsOldReader(t *testing.T) {
	optResetMMDBState(t)
	LoadFromBytes(optMMDBFixture(t, "sing-a"))
	ip := net.ParseIP("1.2.3.4")
	assertCodes := func(want []string) {
		t.Helper()
		if got := IPInstance().LookupCode(ip); !reflect.DeepEqual(got, want) {
			t.Fatalf("LookupCode(%s) = %#v, want %#v", ip, got, want)
		}
	}
	assertCodes([]string{"aa"})

	// Validation failure must not touch the live reader.
	if err := ReplaceIP(filepath.Join(t.TempDir(), "geoip.metadb"), []byte("<html>error page</html>")); err == nil {
		t.Fatal("ReplaceIP accepted invalid data")
	}
	assertCodes([]string{"aa"})

	// Staging failure (directory does not exist) must not touch the live reader.
	missing := filepath.Join(t.TempDir(), "no-such-dir", "geoip.metadb")
	if err := ReplaceIP(missing, optMMDBFixture(t, "sing-b")); err == nil {
		t.Fatal("ReplaceIP succeeded with nonexistent parent directory")
	}
	assertCodes([]string{"aa"})
}

func TestReplaceASNFailureKeepsOldReader(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)
	asnPath := C.Path.ASN()
	if err := os.WriteFile(asnPath, optMMDBFixture(t, "ipinfo-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP("1.2.3.4")
	assertASN := func(wantASN, wantName string) {
		t.Helper()
		asn, name := ASNInstance().LookupASN(ip)
		if asn != wantASN || name != wantName {
			t.Fatalf("LookupASN(%s) = (%q, %q), want (%q, %q)", ip, asn, name, wantASN, wantName)
		}
	}
	assertASN("12345", "TestNet")

	if err := ReplaceASN(filepath.Join(t.TempDir(), "ASN.mmdb"), []byte("<html>error page</html>")); err == nil {
		t.Fatal("ReplaceASN accepted invalid data")
	}
	assertASN("12345", "TestNet")

	missing := filepath.Join(t.TempDir(), "no-such-dir", "ASN.mmdb")
	if err := ReplaceASN(missing, optMMDBFixture(t, "ipinfo-b")); err == nil {
		t.Fatal("ReplaceASN succeeded with nonexistent parent directory")
	}
	assertASN("12345", "TestNet")
}
